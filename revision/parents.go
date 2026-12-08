package revision

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
)

const maxReaderChainDepth = 64

// GraphAccelerator is an optional codec-agnostic capability implemented by
// commit-graph [object.Reader] decorators to supply committer timestamps,
// generation numbers, and first-parent changed-path Bloom filter queries
// without coupling [revision] to wire-format subpackages.
//
// CommitGeneration returns topoLevel == 0 when topological generation numbers
// are unrecorded (which callers must treat as unknown rather than generation 0),
// and saturates at 0x3fffffff (the 30-bit topological level ceiling), which remains
// sound under strict `<` ancestor-reachability pruning.
type GraphAccelerator interface {
	CommitterTime(ctx context.Context, id object.ID) (sec int64, ok bool, err error)
	CommitGeneration(ctx context.Context, id object.ID) (topoLevel uint32, correctedDate uint64, ok bool, err error)
	MayContainChangedPath(ctx context.Context, id object.ID, path string) (bool, error)
}

// BloomPathProvider is an optional capability implemented by [diff.Selector]
// values that expose literal root-relative path hints suitable for first-parent
// changed-path Bloom filter pre-checks.
type BloomPathProvider interface {
	BloomPaths() (paths []string, ok bool)
}

type bloomHintSelector struct {
	base  diff.Selector
	paths []string
}

var (
	_ diff.Selector          = (*bloomHintSelector)(nil)
	_ diff.SelectorUnwrapper = (*bloomHintSelector)(nil)
	_ BloomPathProvider      = (*bloomHintSelector)(nil)
)

type structuralBloomHintSelector struct {
	bloomHintSelector
	structural diff.StructuralSelector
}

var _ diff.StructuralSelector = (*structuralBloomHintSelector)(nil)

// WithBloomPaths wraps sel to advertise literal root-relative paths to
// [GraphAccelerator.MayContainChangedPath] while preserving [diff.SelectorUnwrapper]
// and [diff.StructuralSelector] capabilities. If sel is nil, it returns nil.
func WithBloomPaths(sel diff.Selector, paths ...string) diff.Selector {
	if fn, ok := sel.(diff.SelectorFunc); ok && fn == nil {
		return nil
	}
	if sel == nil {
		return nil
	}
	cleaned := normalizeBloomPaths(paths)
	base := bloomHintSelector{base: sel, paths: cleaned}
	if ss, ok := diff.UnwrapSelectorAs[diff.StructuralSelector](sel); ok {
		return &structuralBloomHintSelector{bloomHintSelector: base, structural: ss}
	}
	return &base
}

func (s *bloomHintSelector) Select(ctx context.Context, in diff.SelectInput) (diff.Selection, error) {
	return s.base.Select(ctx, in)
}

func (s *bloomHintSelector) UnwrapSelector() diff.Selector {
	return s.base
}

func (s *bloomHintSelector) BloomPaths() ([]string, bool) {
	if len(s.paths) == 0 {
		return nil, false
	}
	return slices.Clone(s.paths), true
}

func (s *structuralBloomHintSelector) SelectComponents(ctx context.Context, in diff.StructuralSelectInput) (diff.Selection, error) {
	return s.structural.SelectComponents(ctx, in)
}

func normalizeBloomPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		trimmed := strings.Trim(p, "/")
		if trimmed == "" {
			return nil
		}
		out = append(out, trimmed)
	}
	return out
}

func extractBloomPaths(sel diff.Selector) ([]string, bool) {
	if sel == nil {
		return nil, false
	}
	if bp, ok := diff.UnwrapSelectorAs[BloomPathProvider](sel); ok {
		if paths, usable := bp.BloomPaths(); usable && len(paths) > 0 {
			norm := normalizeBloomPaths(paths)
			if len(norm) > 0 {
				return norm, true
			}
		}
	}
	if dap, ok := diff.UnwrapSelectorAs[diff.DepthAnchorProvider](sel); ok {
		hasWildcard, anchors := dap.MaxDepthAnchors()
		if !hasWildcard && len(anchors) > 0 {
			norm := normalizeBloomPaths(anchors)
			if len(norm) > 0 {
				return norm, true
			}
		}
	}
	return nil, false
}

// LazyCommit constructs a lazy [object.Commit] handle for id bound to r.
func LazyCommit(id object.ID, r object.Reader) (object.Commit, error) {
	if r == nil {
		return nil, &object.InvalidLookupArgumentError{ID: id}
	}
	obj, err := object.NewLazyObject(id, object.KindCommit, nil, r)
	if err != nil {
		return nil, err
	}
	return obj.(object.Commit), nil
}

type parentOverlayLayer struct {
	overrideSource shallow.ParentOverrideSource
	boundarySet    map[object.ID]struct{}
}

type readerChainInfo struct {
	shallow            bool
	hasActiveReplace   bool
	hasParentOverrides bool
	hasActivePromisor  bool
	overlayLayers      []parentOverlayLayer
	accel              GraphAccelerator
	objAccel           ObjectReachabilityAccelerator
	allowGeneration    bool
	allowBloom         bool
}

// lookupEffectiveOverlay inspects parent-override and shallow-boundary layers
// outermost-first so that an outer WithParentOverrides overrides an inner
// ShallowBoundary and vice versa, matching overriddenCommit.Parents stacking.
func (info *readerChainInfo) lookupEffectiveOverlay(id object.ID) ([]object.ID, bool) {
	if info == nil {
		return nil, false
	}
	for _, layer := range info.overlayLayers {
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

func (info *readerChainInfo) canUseBloomForCommit(id object.ID) bool {
	if info == nil || !info.allowBloom || info.accel == nil {
		return false
	}
	if _, matched := info.lookupEffectiveOverlay(id); matched {
		return false
	}
	return true
}

func unwrapRawCommit(c object.Commit) object.Commit {
	if c == nil {
		return nil
	}
	baseID := c.ID()
	cur := c
	for range maxReaderChainDepth {
		u, ok := cur.(interface{ UnwrapObject() object.Object })
		if !ok {
			break
		}
		next, ok := u.UnwrapObject().(object.Commit)
		if !ok || next == nil || next.ID() != baseID {
			break
		}
		cur = next
	}
	return cur
}

// inspectReaderChain walks r step-by-step via CapabilityInterceptor,
// AnyUnwrapper, and StoreUnwrapper without blindly tunneling past active
// replacement or parent-override decorators.
func inspectReaderChain(ctx context.Context, r object.Reader) (*readerChainInfo, error) {
	info := &readerChainInfo{}
	if r == nil {
		return info, nil
	}

	var startFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](r); ok {
		startFmt = f.Format()
	}

	inspectOverlays := func(target any) error {
		if target == nil {
			return nil
		}
		if rs, ok := target.(replace.Source); ok && rs.HasActiveReplacements() {
			info.hasActiveReplace = true
		}
		if pos, ok := target.(shallow.ParentOverrideSource); ok {
			if pos.HasParentOverrides() {
				info.hasParentOverrides = true
				info.overlayLayers = append(info.overlayLayers, parentOverlayLayer{overrideSource: pos})
			}
		}
		boundary, matched, err := LookupShallowBoundaryIfPresent(ctx, startFmt, target)
		if err != nil {
			return err
		}
		if matched && len(boundary) > 0 {
			info.shallow = true
			bset := make(map[object.ID]struct{}, len(boundary))
			for _, bid := range boundary {
				bset[bid] = struct{}{}
			}
			info.overlayLayers = append(info.overlayLayers, parentOverlayLayer{boundarySet: bset})
		}
		return nil
	}

	inspectAccelerators := func(target any) {
		if target == nil {
			return
		}
		if info.accel == nil {
			if ga, ok := target.(GraphAccelerator); ok {
				info.accel = ga
			}
		}
		if info.objAccel == nil && !info.hasActiveReplace && !info.hasParentOverrides && !info.shallow {
			if oa, ok := target.(ObjectReachabilityAccelerator); ok {
				if fn, isFn := oa.(ObjectReachabilityAcceleratorFunc); !isFn || fn != nil {
					info.objAccel = oa
				}
			}
		}
	}

	cur := any(r)
	for range maxReaderChainDepth + 1 {
		if cur == nil {
			break
		}
		if err := InspectNodeAndIntercepted(cur, inspectOverlays); err != nil {
			return nil, err
		}
		_ = InspectNodeAndIntercepted(cur, func(target any) error {
			inspectAccelerators(target)
			return nil
		})
		next, ok := StepReaderCapabilityChain(cur, startFmt)
		if !ok {
			break
		}
		cur = next
	}

	hasProm, err := promisor.HasActivePromisor(ctx, r)
	if err != nil {
		return nil, err
	}
	info.hasActivePromisor = hasProm

	if info.accel != nil {
		info.allowGeneration = !info.hasActiveReplace && !info.hasParentOverrides && !info.shallow
		info.allowBloom = !info.hasActiveReplace
	}
	if info.hasActiveReplace || info.hasParentOverrides || info.shallow {
		info.objAccel = nil
	}
	return info, nil
}

// validateCommitArg checks a single commit argument for nil, valid Format,
// format match against expectedFmt (updating *expectedFmt if unset), non-null
// ID, and KindCommit before any context or graph access.
func validateCommitArg(c object.Commit, expectedFmt *object.Format) error {
	if c == nil {
		return &object.InvalidLookupArgumentError{}
	}
	cFmt := c.Format()
	id := c.ID()
	if !cFmt.Valid() {
		return &object.InvalidIDError{Format: cFmt}
	}
	if id.IsSet() && id.Format() != cFmt {
		return &object.FormatMismatchError{Expected: cFmt, Actual: id.Format(), ID: id}
	}
	if expectedFmt != nil {
		if !expectedFmt.Valid() {
			*expectedFmt = cFmt
		} else if cFmt != *expectedFmt {
			return &object.FormatMismatchError{Expected: *expectedFmt, Actual: cFmt, ID: id}
		}
	}
	if !id.IsSet() || id.IsNull() {
		return &object.InvalidLookupArgumentError{ID: id}
	}
	if k := c.Kind(); k != object.KindCommit {
		return &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindCommit, Actual: k}
	}
	return nil
}

type graphTracker struct {
	readerCache            map[any]*readerChainInfo
	lastReader             object.Reader
	lastReaderInfo         *readerChainInfo
	shallow                bool
	hasActiveReplace       bool
	hasParentOverrides     bool
	hasActivePromisor      bool
	allowMissingCommitCuts bool

	promisedMap       map[object.ID]*PromisedCut
	missingCommitMap  map[object.ID]*PromisedCut
	missingCommitList []object.ID
	absentSet         map[object.ID]struct{}

	commitsByID         map[object.ID]object.Commit
	rawParents          map[object.ID][]object.Commit
	readOrder           []object.ID
	readSet             map[object.ID]struct{}
	adj                 map[object.ID][]object.ID
	hasIncomingFromRead map[object.ID]bool
	sinkClosed          map[object.ID]bool
	hasUncheckedEdges   bool
	cycleVisited        map[object.ID]struct{}
	cycleQueue          []object.ID

	committerTime map[object.ID]int64
	authorTime    map[object.ID]int64
}

func newGraphTracker() *graphTracker {
	return &graphTracker{
		commitsByID:         make(map[object.ID]object.Commit),
		rawParents:          make(map[object.ID][]object.Commit),
		readSet:             make(map[object.ID]struct{}),
		adj:                 make(map[object.ID][]object.ID),
		hasIncomingFromRead: make(map[object.ID]bool),
		sinkClosed:          make(map[object.ID]bool),
	}
}

func (g *graphTracker) applyCachedReaderFlags(info *readerChainInfo) {
	if info.shallow {
		g.shallow = true
	}
	if info.hasActiveReplace {
		g.hasActiveReplace = true
	}
	if info.hasParentOverrides {
		g.hasParentOverrides = true
	}
	if info.hasActivePromisor {
		g.hasActivePromisor = true
	}
}

func (g *graphTracker) inspectCommitReader(ctx context.Context, c object.Commit) (*readerChainInfo, error) {
	r := object.BoundReader(c)
	if r == nil {
		return &readerChainInfo{}, nil
	}
	if g.lastReaderInfo != nil && object.SameReader(g.lastReader, r) {
		g.applyCachedReaderFlags(g.lastReaderInfo)
		return g.lastReaderInfo, nil
	}
	rv := reflect.ValueOf(r)
	comparable := rv.IsValid() && (rv.Kind() == reflect.Pointer || rv.Comparable())
	if comparable && g.readerCache != nil {
		if cached, ok := g.readerCache[r]; ok {
			g.applyCachedReaderFlags(cached)
			g.lastReader = r
			g.lastReaderInfo = cached
			return cached, nil
		}
	}
	info, err := inspectReaderChain(ctx, r)
	if err != nil {
		return nil, err
	}
	g.applyCachedReaderFlags(info)
	if comparable {
		if g.readerCache == nil {
			g.readerCache = make(map[any]*readerChainInfo, 2)
		}
		g.readerCache[r] = info
		g.lastReader = r
		g.lastReaderInfo = info
	}
	return info, nil
}

func (g *graphTracker) recordPromised(id object.ID, started, excluded bool) {
	if g.promisedMap == nil {
		g.promisedMap = make(map[object.ID]*PromisedCut)
	}
	if g.absentSet == nil {
		g.absentSet = make(map[object.ID]struct{})
	}
	g.absentSet[id] = struct{}{}
	cut, ok := g.promisedMap[id]
	if !ok {
		cut = &PromisedCut{ID: id}
		g.promisedMap[id] = cut
	}
	if started {
		cut.Started = true
	}
	if excluded {
		cut.Excluded = true
	}
}

func (g *graphTracker) recordMissingCommitCut(id object.ID, started, excluded bool) {
	if g.missingCommitMap == nil {
		g.missingCommitMap = make(map[object.ID]*PromisedCut)
	}
	if g.absentSet == nil {
		g.absentSet = make(map[object.ID]struct{})
	}
	g.absentSet[id] = struct{}{}
	cut, ok := g.missingCommitMap[id]
	if !ok {
		cut = &PromisedCut{ID: id}
		g.missingCommitMap[id] = cut
		g.missingCommitList = append(g.missingCommitList, id)
	}
	if started {
		cut.Started = true
	}
	if excluded {
		cut.Excluded = true
	}
}

func (g *graphTracker) recordKnownAbsentCut(id object.ID, started, excluded bool) {
	if g.missingCommitMap != nil {
		if _, isMissing := g.missingCommitMap[id]; isMissing {
			g.recordMissingCommitCut(id, started, excluded)
			return
		}
	}
	g.recordPromised(id, started, excluded)
}

func (g *graphTracker) isAbsentPromised(id object.ID) bool {
	if g.absentSet == nil {
		return false
	}
	_, ok := g.absentSet[id]
	return ok
}

func (g *graphTracker) promisedCuts() []PromisedCut {
	if len(g.promisedMap) == 0 {
		return nil
	}
	ids := make([]object.ID, 0, len(g.promisedMap))
	for id := range g.promisedMap {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	out := make([]PromisedCut, len(ids))
	for i, id := range ids {
		out[i] = *g.promisedMap[id]
	}
	return out
}

func (g *graphTracker) missingCommitCuts() []PromisedCut {
	if len(g.missingCommitMap) == 0 {
		return nil
	}
	ids := make([]object.ID, 0, len(g.missingCommitMap))
	for id := range g.missingCommitMap {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	out := make([]PromisedCut, len(ids))
	for i, id := range ids {
		out[i] = *g.missingCommitMap[id]
	}
	return out
}

func isPromisedErr(err error, fallbackID object.ID) (object.ID, bool) {
	if !errors.Is(err, promisor.ErrPromised) {
		return object.ID{}, false
	}
	var pe *promisor.PromisedError
	if errors.As(err, &pe) && pe != nil && pe.ID.IsSet() {
		return pe.ID, true
	}
	return fallbackID, true
}

func isMissingCommitErr(err error, fallbackID object.ID) (object.ID, bool) {
	if errors.Is(err, promisor.ErrPromised) || !errors.Is(err, object.ErrNotFound) {
		return object.ID{}, false
	}
	var me *object.MissingObjectError
	if errors.As(err, &me) && me != nil && me.ID.IsSet() {
		return me.ID, true
	}
	return fallbackID, true
}

// loadRawParents resolves c's effective raw parent list after shallow-boundary
// and parent-override rules, without yet probing each parent object's presence.
// If c itself is an absent promised commit (or an admitted absent commit cut),
// present is false and err is nil.
func (g *graphTracker) loadRawParents(ctx context.Context, c object.Commit, started, excluded bool) (parents []object.Commit, present bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	id := c.ID()
	if g.isAbsentPromised(id) {
		g.recordKnownAbsentCut(id, started, excluded)
		return nil, false, nil
	}
	info, err := g.inspectCommitReader(ctx, c)
	if err != nil {
		return nil, false, object.AttachSourceErrorID(id, err)
	}
	if cached, ok := g.rawParents[id]; ok {
		return cached, true, nil
	}

	if overrideIDs, matched := info.lookupEffectiveOverlay(id); matched {
		// Unwrap outer override/shallow wrappers so backing-store presence (and
		// absent-promised status) of c itself is verified via raw Parents(ctx).
		if _, err := unwrapRawCommit(c).Parents(ctx); err != nil {
			if pid, ok := isPromisedErr(err, id); ok && pid == id {
				g.recordPromised(id, started, excluded)
				return nil, false, nil
			}
			if g.allowMissingCommitCuts {
				if mid, ok := isMissingCommitErr(err, id); ok && mid == id {
					g.recordMissingCommitCut(id, started, excluded)
					return nil, false, nil
				}
			}
			return nil, false, object.AttachSourceErrorID(id, err)
		}
		if len(overrideIDs) == 0 {
			g.commitsByID[id] = c
			g.rawParents[id] = nil
			return nil, true, nil
		}
		r := object.BoundReader(c)
		resolved := make([]object.Commit, len(overrideIDs))
		for i, pid := range overrideIDs {
			if !pid.Format().Valid() {
				return nil, false, &object.InvalidIDError{Format: pid.Format()}
			}
			if pid.Format() != c.Format() {
				return nil, false, &object.FormatMismatchError{Expected: c.Format(), Actual: pid.Format(), ID: pid}
			}
			if r == nil {
				return nil, false, &object.MissingObjectError{ID: pid}
			}
			lp, err := LazyCommit(pid, r)
			if err != nil {
				return nil, false, err
			}
			resolved[i] = lp
		}
		g.commitsByID[id] = c
		g.rawParents[id] = resolved
		return resolved, true, nil
	}

	ps, err := c.Parents(ctx)
	if err != nil {
		if pid, ok := isPromisedErr(err, id); ok && pid == id {
			g.recordPromised(id, started, excluded)
			return nil, false, nil
		}
		if g.allowMissingCommitCuts {
			if mid, ok := isMissingCommitErr(err, id); ok && mid == id {
				g.recordMissingCommitCut(id, started, excluded)
				return nil, false, nil
			}
		}
		return nil, false, object.AttachSourceErrorID(id, err)
	}
	for _, p := range ps {
		if err := validateCommitArg(p, nil); err != nil {
			return nil, false, err
		}
		if p.Format() != c.Format() {
			return nil, false, &object.FormatMismatchError{Expected: c.Format(), Actual: p.Format(), ID: p.ID()}
		}
	}
	g.commitsByID[id] = c
	g.rawParents[id] = ps
	return ps, true, nil
}

// probeCommitPresent checks whether p exists (or is an absent promised commit)
// via loadRawParents (reading only Parents(ctx), never Size(ctx) or raw wire
// bytes) without marking p as a traversed vertex in readSet.
func (g *graphTracker) probeCommitPresent(ctx context.Context, p object.Commit, started, excluded bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	id := p.ID()
	if g.isAbsentPromised(id) {
		g.recordKnownAbsentCut(id, started, excluded)
		return false, nil
	}
	if _, ok := g.rawParents[id]; ok {
		return true, nil
	}
	if _, ok := g.committerTime[id]; ok {
		return true, nil
	}
	_, present, err := g.loadRawParents(ctx, p, started, excluded)
	return present, err
}

// probeNonFollowedParentPromised checks whether a non-followed parent p (such as
// raw[1:] under FirstParent or a tip's unwalked parent under NoWalk) is an
// absent promised commit — recording PromisedCut and returning false so it is
// omitted from visible Parents/OriginalParents — without failing on non-followed
// ErrNotFound links, while propagating cancellation and corrupt/storage errors.
func (g *graphTracker) probeNonFollowedParentPromised(ctx context.Context, p object.Commit, started, excluded bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	id := p.ID()
	if g.promisedMap != nil {
		if _, ok := g.promisedMap[id]; ok {
			g.recordPromised(id, started, excluded)
			return false, nil
		}
	}
	if g.missingCommitMap != nil {
		if _, ok := g.missingCommitMap[id]; ok {
			return true, nil
		}
	}
	if _, ok := g.rawParents[id]; ok {
		return true, nil
	}
	if _, ok := g.committerTime[id]; ok {
		return true, nil
	}
	prevAllow := g.allowMissingCommitCuts
	g.allowMissingCommitCuts = false
	_, present, err := g.loadRawParents(ctx, p, started, excluded)
	g.allowMissingCommitCuts = prevAllow
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		if errors.Is(err, object.ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	return present, nil
}

// expandCommitTopology loads c's raw parents (honoring shallow and override
// rules), records c and its candidate parent edges in readSet (detecting any
// cycle among commits read so far, including self-loops, without eagerly
// reading unvisited parents), and returns candidate parent handles. Any parent
// later discovered to be an absent promised commit is never added to readSet,
// so its incident edges remain inactive.
func (g *graphTracker) expandCommitTopology(
	ctx context.Context,
	c object.Commit,
	started, excluded bool,
	firstParentOnly bool,
	checkCycles bool,
) (parents []object.Commit, present bool, err error) {
	raw, present, err := g.loadRawParents(ctx, c, started, excluded)
	if err != nil || !present {
		return nil, present, err
	}
	limit := raw
	if firstParentOnly && len(limit) > 1 {
		limit = limit[:1]
	}
	out := make([]object.Commit, 0, len(limit))
	edgeIDs := make([]object.ID, 0, len(limit))
	for _, p := range limit {
		pid := p.ID()
		if g.isAbsentPromised(pid) {
			g.recordKnownAbsentCut(pid, started, excluded)
			continue
		}
		if existing, have := g.commitsByID[pid]; have {
			p = existing
		} else {
			g.commitsByID[pid] = p
		}
		out = append(out, p)
		edgeIDs = append(edgeIDs, pid)
	}
	if err := g.recordReadVertexOwned(c.ID(), edgeIDs, checkCycles); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func (g *graphTracker) getCommitterTime(ctx context.Context, c object.Commit, started, excluded bool) (sec int64, present bool, err error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	id := c.ID()
	if g.isAbsentPromised(id) {
		g.recordKnownAbsentCut(id, started, excluded)
		return 0, false, nil
	}
	if g.committerTime != nil {
		if ts, ok := g.committerTime[id]; ok {
			return ts, true, nil
		}
	}
	info, err := g.inspectCommitReader(ctx, c)
	if err != nil {
		return 0, false, object.AttachSourceErrorID(id, err)
	}
	if info.accel != nil && !info.hasActiveReplace {
		ts, ok, aErr := info.accel.CommitterTime(ctx, id)
		if aErr != nil {
			if pid, pOK := isPromisedErr(aErr, id); pOK && pid == id {
				g.recordPromised(id, started, excluded)
				return 0, false, nil
			}
			if !errors.Is(aErr, object.ErrNotFound) {
				return 0, false, object.AttachSourceErrorID(id, aErr)
			}
		} else if ok {
			if g.committerTime == nil {
				g.committerTime = make(map[object.ID]int64)
			}
			g.committerTime[id] = ts
			if _, have := g.commitsByID[id]; !have {
				g.commitsByID[id] = c
			}
			return ts, true, nil
		}
	}
	ident, err := c.Committer(ctx)
	if err != nil {
		if pid, ok := isPromisedErr(err, id); ok && pid == id {
			g.recordPromised(id, started, excluded)
			return 0, false, nil
		}
		if g.allowMissingCommitCuts {
			if mid, ok := isMissingCommitErr(err, id); ok && mid == id {
				g.recordMissingCommitCut(id, started, excluded)
				return 0, false, nil
			}
		}
		return 0, false, object.AttachSourceErrorID(id, err)
	}
	if g.committerTime == nil {
		g.committerTime = make(map[object.ID]int64)
	}
	g.committerTime[id] = ident.When.Seconds
	if _, have := g.commitsByID[id]; !have {
		g.commitsByID[id] = c
	}
	return ident.When.Seconds, true, nil
}

func (g *graphTracker) getAuthorTime(ctx context.Context, c object.Commit, started, excluded bool) (sec int64, present bool, err error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	id := c.ID()
	if g.isAbsentPromised(id) {
		g.recordKnownAbsentCut(id, started, excluded)
		return 0, false, nil
	}
	if g.authorTime != nil {
		if ts, ok := g.authorTime[id]; ok {
			return ts, true, nil
		}
	}
	if _, err := g.inspectCommitReader(ctx, c); err != nil {
		return 0, false, object.AttachSourceErrorID(id, err)
	}
	ident, err := c.Author(ctx)
	if err != nil {
		if pid, ok := isPromisedErr(err, id); ok && pid == id {
			g.recordPromised(id, started, excluded)
			return 0, false, nil
		}
		if g.allowMissingCommitCuts {
			if mid, ok := isMissingCommitErr(err, id); ok && mid == id {
				g.recordMissingCommitCut(id, started, excluded)
				return 0, false, nil
			}
		}
		return 0, false, object.AttachSourceErrorID(id, err)
	}
	if g.authorTime == nil {
		g.authorTime = make(map[object.ID]int64)
	}
	g.authorTime[id] = ident.When.Seconds
	if _, have := g.commitsByID[id]; !have {
		g.commitsByID[id] = c
	}
	return ident.When.Seconds, true, nil
}

// recordReadVertex registers u and its effective outgoing edgeIDs in the read
// subgraph. An edge x -> y is active iff x is in readSet and (y == x or y is
// in readSet), ensuring unvisited history beyond queued parents is never
// eagerly scanned while any cycle among read commits is deterministically
// reported regardless of visit order.
func (g *graphTracker) recordReadVertex(u object.ID, edgeIDs []object.ID, checkCycles bool) error {
	return g.recordReadVertexOwned(u, slices.Clone(edgeIDs), checkCycles)
}

func (g *graphTracker) recordReadVertexOwned(u object.ID, ownedEdges []object.ID, checkCycles bool) error {
	_, alreadyRead := g.readSet[u]
	if !alreadyRead {
		g.readSet[u] = struct{}{}
		g.readOrder = append(g.readOrder, u)
	} else if len(g.sinkClosed) > 0 {
		oldEdges := g.adj[u]
		for _, e := range ownedEdges {
			if !slices.Contains(oldEdges, e) {
				clear(g.sinkClosed)
				break
			}
		}
	}
	g.adj[u] = ownedEdges
	for _, v := range ownedEdges {
		if v != u {
			g.hasIncomingFromRead[v] = true
		}
	}
	if !checkCycles {
		if len(ownedEdges) > 0 {
			g.hasUncheckedEdges = true
			if len(g.sinkClosed) > 0 {
				clear(g.sinkClosed)
			}
		}
		return nil
	}
	return g.checkSubgraphCycleAt(u)
}

func (g *graphTracker) updateReadEdges(u object.ID, edgeIDs []object.ID, checkCycles bool) error {
	if _, seen := g.readSet[u]; !seen {
		return g.recordReadVertex(u, edgeIDs, checkCycles)
	}
	if len(g.sinkClosed) > 0 {
		oldEdges := g.adj[u]
		for _, e := range edgeIDs {
			if !slices.Contains(oldEdges, e) {
				clear(g.sinkClosed)
				break
			}
		}
	}
	cloned := slices.Clone(edgeIDs)
	g.adj[u] = cloned
	for _, v := range cloned {
		if v != u {
			g.hasIncomingFromRead[v] = true
		}
	}
	if !checkCycles {
		if len(cloned) > 0 {
			g.hasUncheckedEdges = true
			if len(g.sinkClosed) > 0 {
				clear(g.sinkClosed)
			}
		}
		return nil
	}
	return g.checkSubgraphCycleAt(u)
}

func (g *graphTracker) markSubgraphSinkClosed(ids map[object.ID]struct{}) {
	if g == nil || g.hasUncheckedEdges || len(ids) == 0 {
		return
	}
	if g.sinkClosed == nil {
		g.sinkClosed = make(map[object.ID]bool, len(ids))
	}
	for id := range ids {
		if _, ok := g.readSet[id]; ok {
			g.sinkClosed[id] = true
		}
	}
}

func (g *graphTracker) checkSubgraphCycleAt(u object.ID) error {
	if g.hasUncheckedEdges {
		if cycle := g.extractCanonicalCycle(); len(cycle) > 0 {
			return &GraphCycleError{Cycle: cycle}
		}
		g.hasUncheckedEdges = false
		return nil
	}
	if !g.hasCycleFrom(u) {
		return nil
	}
	return &GraphCycleError{Cycle: g.extractCanonicalCycle()}
}

func (g *graphTracker) isActiveNeighbor(u, v object.ID) bool {
	if u == v {
		return true
	}
	_, ok := g.readSet[v]
	return ok
}

func (g *graphTracker) hasCycleFrom(start object.ID) bool {
	neighbors := g.adj[start]
	if len(neighbors) == 0 {
		if !g.hasUncheckedEdges {
			g.sinkClosed[start] = true
		}
		return false
	}
	hasOpenActive := false
	hasUnexpanded := false
	for _, v := range neighbors {
		if v == start {
			return true
		}
		if g.sinkClosed[v] || g.isAbsentPromised(v) {
			continue
		}
		if _, inRead := g.readSet[v]; inRead {
			hasOpenActive = true
		} else {
			hasUnexpanded = true
		}
	}
	if !hasOpenActive {
		if !hasUnexpanded && !g.hasUncheckedEdges {
			g.sinkClosed[start] = true
		}
		return false
	}
	if !g.hasIncomingFromRead[start] {
		return false
	}
	if g.cycleVisited == nil {
		g.cycleVisited = make(map[object.ID]struct{})
	} else {
		clear(g.cycleVisited)
	}
	queue := g.cycleQueue[:0]
	for _, v := range neighbors {
		if g.sinkClosed[v] || g.isAbsentPromised(v) {
			continue
		}
		if _, inRead := g.readSet[v]; !inRead {
			continue
		}
		if _, ok := g.cycleVisited[v]; !ok {
			g.cycleVisited[v] = struct{}{}
			queue = append(queue, v)
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, nxt := range g.adj[cur] {
			if nxt == start {
				g.cycleQueue = queue[:0]
				return true
			}
			if g.sinkClosed[nxt] || g.isAbsentPromised(nxt) {
				continue
			}
			if _, inRead := g.readSet[nxt]; !inRead {
				hasUnexpanded = true
				continue
			}
			if _, ok := g.cycleVisited[nxt]; !ok {
				g.cycleVisited[nxt] = struct{}{}
				queue = append(queue, nxt)
			}
		}
	}
	if !hasUnexpanded && !g.hasUncheckedEdges {
		g.sinkClosed[start] = true
		for _, v := range queue {
			g.sinkClosed[v] = true
		}
	}
	g.cycleQueue = queue[:0]
	return false
}

// extractCanonicalCycle computes a visit-order-independent cycle over the read
// subgraph using Tarjan's strongly connected components over sorted read IDs,
// choosing the cyclic SCC containing the lexicographically smallest commit ID
// startID and returning the lexicographically shortest directed cycle
// [startID, ..., startID].
func (g *graphTracker) extractCanonicalCycle() []object.ID {
	verts := slices.Clone(g.readOrder)
	object.SortIDs(verts)
	if len(verts) == 0 {
		return nil
	}

	var (
		index   = 0
		indices = make(map[object.ID]int, len(verts))
		lowlink = make(map[object.ID]int, len(verts))
		onStack = make(map[object.ID]bool, len(verts))
		stack   []object.ID
		sccs    [][]object.ID
	)

	var strongConnect func(v object.ID)
	strongConnect = func(v object.ID) {
		index++
		indices[v] = index
		lowlink[v] = index
		stack = append(stack, v)
		onStack[v] = true

		neighbors := slices.Clone(g.adj[v])
		object.SortIDs(neighbors)
		for _, w := range neighbors {
			if !g.isActiveNeighbor(v, w) {
				continue
			}
			if indices[w] == 0 {
				strongConnect(w)
				if lowlink[w] < lowlink[v] {
					lowlink[v] = lowlink[w]
				}
			} else if onStack[w] && indices[w] < lowlink[v] {
				lowlink[v] = indices[w]
			}
		}

		if lowlink[v] == indices[v] {
			var comp []object.ID
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == v {
					break
				}
			}
			object.SortIDs(comp)
			sccs = append(sccs, comp)
		}
	}

	for _, v := range verts {
		if indices[v] == 0 {
			strongConnect(v)
		}
	}

	var chosenSCC []object.ID
	for _, comp := range sccs {
		cyclic := len(comp) > 1
		if !cyclic && len(comp) == 1 {
			only := comp[0]
			if slices.Contains(g.adj[only], only) {
				cyclic = true
			}
		}
		if !cyclic {
			continue
		}
		if len(chosenSCC) == 0 || object.CompareID(comp[0], chosenSCC[0]) < 0 {
			chosenSCC = comp
		}
	}
	if len(chosenSCC) == 0 {
		return nil
	}

	startID := chosenSCC[0]
	if slices.Contains(g.adj[startID], startID) {
		return []object.ID{startID, startID}
	}
	inComp := make(map[object.ID]struct{}, len(chosenSCC))
	for _, id := range chosenSCC {
		inComp[id] = struct{}{}
	}

	parentMap := make(map[object.ID]object.ID, len(chosenSCC))
	visited := make(map[object.ID]bool, len(chosenSCC))
	var queue []object.ID

	firstNeighbors := slices.Clone(g.adj[startID])
	object.SortIDs(firstNeighbors)
	firstNeighbors = slices.Compact(firstNeighbors)
	for _, nb := range firstNeighbors {
		if _, ok := inComp[nb]; !ok || nb == startID {
			continue
		}
		visited[nb] = true
		parentMap[nb] = startID
		queue = append(queue, nb)
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		nbs := slices.Clone(g.adj[cur])
		object.SortIDs(nbs)
		nbs = slices.Compact(nbs)
		for _, nb := range nbs {
			if nb == startID {
				var rev []object.ID
				rev = append(rev, startID)
				for x := cur; x != startID; x = parentMap[x] {
					rev = append(rev, x)
				}
				rev = append(rev, startID)
				slices.Reverse(rev)
				return rev
			}
			if _, ok := inComp[nb]; !ok || visited[nb] {
				continue
			}
			visited[nb] = true
			parentMap[nb] = cur
			queue = append(queue, nb)
		}
	}
	return nil
}

// StoredParents returns c's stored commit-header parents after any active
// object replacement, bypassing outer shallow-boundary or parent-override
// wrappers on c so callers (such as first-bad bisection parent classification)
// can inspect stored parent edges that were cut by shallow boundaries.
func StoredParents(ctx context.Context, c object.Commit) ([]object.Commit, error) {
	if ctx == nil {
		panic("revision: nil context.Context is misuse")
	}
	if err := validateCommitArg(c, nil); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw := unwrapRawCommit(c)
	_, isProvenance := raw.(replace.ProvenanceObject)
	if !isProvenance && object.HasInMemoryPayload(raw) {
		ps, err := raw.Parents(ctx)
		if err != nil {
			return nil, object.AttachSourceErrorID(c.ID(), err)
		}
		if r := object.BoundReader(c); r != nil {
			out := make([]object.Commit, len(ps))
			for i, p := range ps {
				if bound, ok := object.BindReader(p, r).(object.Commit); ok && bound != nil {
					out[i] = bound
				} else {
					out[i] = p
				}
			}
			return out, nil
		}
		return ps, nil
	}
	boundR := object.BoundReader(c)
	if boundR == nil {
		boundR = object.BoundReader(raw)
	}
	headerReader, err := object.NewLazyObject(raw.ID(), object.KindCommit, raw, boundR)
	if err != nil {
		return nil, object.AttachSourceErrorID(c.ID(), err)
	}
	ps, err := headerReader.(object.Commit).Parents(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(c.ID(), err)
	}
	return ps, nil
}

// ExpandParentsOptions configures parent expansion and absent-promised-cut
// attribution on [GraphTracker.ExpandParents].
type ExpandParentsOptions struct {
	// Started records PromisedCut.Started when c or a discovered absent
	// promised parent lies on the positive (started) side of traversal.
	Started bool
	// Excluded records PromisedCut.Excluded when c or a discovered absent
	// promised parent lies on the negative (excluded) side of traversal.
	Excluded bool
	// FirstParentOnly restricts returned parents to at most the first parent.
	FirstParentOnly bool
	// CheckCycles reports [*GraphCycleError] if c's active edges form a cycle
	// in the visited subgraph.
	CheckCycles bool
}

// DefaultExpandParentsOptions returns [ExpandParentsOptions] with zero-value
// defaults (no started/excluded attribution, all parents, cycle checks off).
func DefaultExpandParentsOptions() ExpandParentsOptions {
	return ExpandParentsOptions{}
}

// GraphTracker provides shared shallow-boundary, parent-override,
// absent-promised-cut, cycle-detection, and [GraphAccelerator] committer-time
// tracking for revision subpackages (such as describe, bisect, and blame)
// without duplicating reader-chain inspection. The zero value is ready for use.
type GraphTracker struct {
	inner *graphTracker
}

// NewGraphTracker constructs a fresh [GraphTracker].
func NewGraphTracker() *GraphTracker {
	return &GraphTracker{inner: newGraphTracker()}
}

func (t *GraphTracker) ensureInner() *graphTracker {
	if t == nil {
		panic("revision: nil *GraphTracker is misuse")
	}
	if t.inner == nil {
		t.inner = newGraphTracker()
	}
	return t.inner
}

// InspectCommits pre-inspects each commit's bound [object.Reader] so shallow
// state is recorded even when traversal terminates before reaching a shallow
// boundary commit.
func (t *GraphTracker) InspectCommits(ctx context.Context, commits ...object.Commit) error {
	if t == nil {
		panic("revision: nil *GraphTracker is misuse")
	}
	if ctx == nil {
		panic("revision: nil context.Context is misuse")
	}
	if err := validateCommitsInput(commits...); err != nil {
		return err
	}
	return inspectAllReaders(ctx, t.ensureInner(), commits...)
}

// ExpandParents resolves c's effective parents after shallow-boundary,
// parent-override, and absent-promised-cut rules, recording c in the visited
// subgraph and checking for cycles when opts.CheckCycles is true.
func (t *GraphTracker) ExpandParents(
	ctx context.Context,
	c object.Commit,
	opts ExpandParentsOptions,
) (parents []object.Commit, present bool, err error) {
	if t == nil {
		panic("revision: nil *GraphTracker is misuse")
	}
	if ctx == nil {
		panic("revision: nil context.Context is misuse")
	}
	if err := validateCommitArg(c, nil); err != nil {
		return nil, false, err
	}
	return t.ensureInner().expandCommitTopology(
		ctx,
		c,
		opts.Started,
		opts.Excluded,
		opts.FirstParentOnly,
		opts.CheckCycles,
	)
}

// ProbePresent reports whether c exists in its bound reader. When c is an
// absent promised commit, it records a [PromisedCut] with Started and Excluded
// OR-merged from started and excluded and returns (false, nil).
func (t *GraphTracker) ProbePresent(ctx context.Context, c object.Commit, started, excluded bool) (bool, error) {
	if t == nil {
		panic("revision: nil *GraphTracker is misuse")
	}
	if ctx == nil {
		panic("revision: nil context.Context is misuse")
	}
	if err := validateCommitArg(c, nil); err != nil {
		return false, err
	}
	return t.ensureInner().probeCommitPresent(ctx, c, started, excluded)
}

// CommitterTime returns c's committer Unix timestamp (consulting any eligible
// [GraphAccelerator] when no active replacement applies). When c is an absent
// promised commit, it records a [PromisedCut] with Started and Excluded
// OR-merged from started and excluded and returns (0, false, nil).
func (t *GraphTracker) CommitterTime(ctx context.Context, c object.Commit, started, excluded bool) (sec int64, present bool, err error) {
	if t == nil {
		panic("revision: nil *GraphTracker is misuse")
	}
	if ctx == nil {
		panic("revision: nil context.Context is misuse")
	}
	if err := validateCommitArg(c, nil); err != nil {
		return 0, false, err
	}
	return t.ensureInner().getCommitterTime(ctx, c, started, excluded)
}

// Shallow reports whether any inspected commit reader had shallow boundaries.
func (t *GraphTracker) Shallow() bool {
	if t == nil {
		panic("revision: nil *GraphTracker is misuse")
	}
	if t.inner == nil {
		return false
	}
	return t.inner.shallow
}

// PromisedCuts returns the sorted [PromisedCut] slice accumulated so far.
func (t *GraphTracker) PromisedCuts() []PromisedCut {
	if t == nil {
		panic("revision: nil *GraphTracker is misuse")
	}
	if t.inner == nil {
		return nil
	}
	return t.inner.promisedCuts()
}

// MayContainChangedPathFirstParent reports whether path may have changed in c
// relative to firstParentID, returning (false, nil) only when c's reader chain
// exposes an eligible [GraphAccelerator] (free of active replacements, parent
// overrides on c, or shallow truncation on c), c's raw first parent equals
// firstParentID, and MayContainChangedPath returns false.
func (t *GraphTracker) MayContainChangedPathFirstParent(
	ctx context.Context,
	c object.Commit,
	firstParentID object.ID,
	path string,
) (bool, error) {
	if t == nil {
		panic("revision: nil *GraphTracker is misuse")
	}
	if ctx == nil {
		panic("revision: nil context.Context is misuse")
	}
	if err := validateCommitArg(c, nil); err != nil {
		return true, err
	}
	g := t.ensureInner()
	cid := c.ID()
	raw, haveRaw := g.rawParents[cid]
	if !haveRaw {
		var pres bool
		var err error
		raw, pres, err = g.loadRawParents(ctx, c, true, false)
		if err != nil {
			return true, err
		}
		if !pres {
			return true, nil
		}
	}
	if len(raw) == 0 || raw[0].ID() != firstParentID {
		return true, nil
	}
	info, err := g.inspectCommitReader(ctx, c)
	if err != nil {
		return true, object.AttachSourceErrorID(cid, err)
	}
	if !info.canUseBloomForCommit(cid) {
		return true, nil
	}
	may, err := info.accel.MayContainChangedPath(ctx, cid, path)
	if err != nil {
		return true, object.AttachSourceErrorID(cid, err)
	}
	return may, nil
}
