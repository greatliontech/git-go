package revision

import (
	"cmp"
	"context"
	"errors"
	"reflect"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
)

func sameComparableAccel(a, b GraphAccelerator) bool {
	if a == nil || b == nil {
		return false
	}
	ra := reflect.ValueOf(a)
	rb := reflect.ValueOf(b)
	if ra.Type() != rb.Type() {
		return false
	}
	if ra.Kind() == reflect.Pointer {
		return a == b
	}
	return ra.Comparable() && rb.Comparable() && a == b
}

// AncestryResult holds the outcome of [IsAncestor].
type AncestryResult struct {
	IsAncestor   bool
	Shallow      bool
	PromisedCuts []PromisedCut
}

// AheadBehindResult holds the exact ahead/behind set cardinalities of [AheadBehind].
type AheadBehindResult struct {
	Ahead        int
	Behind       int
	Shallow      bool
	PromisedCuts []PromisedCut
}

// MergeBasesResult holds the merge-base list computed by two-way, multi-way, or
// octopus merge-base queries.
type MergeBasesResult struct {
	Bases        []object.Commit
	Shallow      bool
	PromisedCuts []PromisedCut
}

// SingleMergeBaseResult holds the outcome of [SingleMergeBase].
type SingleMergeBaseResult struct {
	Base         object.Commit
	Multiple     bool
	Shallow      bool
	PromisedCuts []PromisedCut
}

// Found reports whether at least one merge base was found.
func (r SingleMergeBaseResult) Found() bool {
	return r.Base != nil
}

// IndependentResult holds the independent tip subset computed by [Independent].
type IndependentResult struct {
	Commits      []object.Commit
	Shallow      bool
	PromisedCuts []PromisedCut
}

func validateCommitsInput(commits ...object.Commit) error {
	var expectedFmt object.Format
	for _, c := range commits {
		if err := validateCommitArg(c, &expectedFmt); err != nil {
			return err
		}
	}
	return nil
}

// inspectAllReaders pre-inspects each commit's bound Reader so Shallow is
// reported accurately even when traversal finishes before reaching a boundary
// commit.
func inspectAllReaders(ctx context.Context, g *graphTracker, commits ...object.Commit) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, c := range commits {
		if _, err := g.inspectCommitReader(ctx, c); err != nil {
			return object.AttachSourceErrorID(c.ID(), err)
		}
	}
	return nil
}

// expandAllReachable performs a topology-only BFS from seed commits (reading
// only Commit.Parents), returning the set of visible reachable commit IDs and
// detecting any cycle among read commits.
func expandAllReachable(
	ctx context.Context,
	g *graphTracker,
	seeds []object.Commit,
	started, excluded bool,
) (map[object.ID]struct{}, error) {
	reached := make(map[object.ID]struct{}, len(seeds))
	queue := make([]object.Commit, 0, len(seeds))
	enqueued := make(map[object.ID]struct{}, len(seeds))

	for _, s := range seeds {
		sid := s.ID()
		if _, dup := enqueued[sid]; dup {
			continue
		}
		enqueued[sid] = struct{}{}
		queue = append(queue, s)
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		queue[head] = nil
		cid := cur.ID()
		if _, done := reached[cid]; done {
			continue
		}
		parents, present, err := g.expandCommitTopology(ctx, cur, started, excluded, false, true)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		reached[cid] = struct{}{}
		for _, p := range parents {
			pid := p.ID()
			if _, done := reached[pid]; done {
				continue
			}
			if _, dup := enqueued[pid]; dup {
				continue
			}
			enqueued[pid] = struct{}{}
			queue = append(queue, p)
		}
	}
	g.markSubgraphSinkClosed(reached)
	return reached, nil
}

const maxUnsaturatedTopoLevel uint32 = 0x3fffffff - 1

type genMode uint8

const (
	genModeUnset genMode = iota
	genModeCorr
	genModeTopo
)

type monotoneGen struct {
	g     *graphTracker
	accel GraphAccelerator
	mode  genMode
	keys  map[object.ID]uint64
}

func newMonotoneGen(ctx context.Context, g *graphTracker, seeds ...object.Commit) (*monotoneGen, bool, error) {
	if g == nil || g.shallow || g.hasActivePromisor || len(seeds) == 0 {
		return nil, false, nil
	}
	var shared GraphAccelerator
	for _, s := range seeds {
		info, err := g.inspectCommitReader(ctx, s)
		if err != nil {
			return nil, false, object.AttachSourceErrorID(s.ID(), err)
		}
		if g.shallow || g.hasActivePromisor || !info.allowGeneration || info.accel == nil {
			return nil, false, nil
		}
		if shared == nil {
			shared = info.accel
		} else if !sameComparableAccel(shared, info.accel) {
			return nil, false, nil
		}
	}
	if shared == nil {
		return nil, false, nil
	}
	return &monotoneGen{
		g:     g,
		accel: shared,
		keys:  make(map[object.ID]uint64, len(seeds)*4),
	}, true, nil
}

func (mg *monotoneGen) keyOf(ctx context.Context, c object.Commit) (uint64, bool, error) {
	if mg == nil || mg.g.shallow || mg.g.hasActivePromisor {
		return 0, false, nil
	}
	cid := c.ID()
	if k, have := mg.keys[cid]; have {
		return k, true, nil
	}
	info, err := mg.g.inspectCommitReader(ctx, c)
	if err != nil {
		return 0, false, object.AttachSourceErrorID(cid, err)
	}
	if mg.g.shallow || mg.g.hasActivePromisor || !info.allowGeneration || !sameComparableAccel(mg.accel, info.accel) {
		return 0, false, nil
	}
	topo, corr, ok, gErr := mg.accel.CommitGeneration(ctx, cid)
	if gErr != nil {
		if errors.Is(gErr, context.Canceled) || errors.Is(gErr, context.DeadlineExceeded) {
			return 0, false, gErr
		}
		if errors.Is(gErr, object.ErrNotFound) || errors.Is(gErr, promisorErrSentinel(gErr)) {
			return 0, false, nil
		}
		return 0, false, object.AttachSourceErrorID(cid, gErr)
	}
	if !ok {
		return 0, false, nil
	}
	var k uint64
	switch mg.mode {
	case genModeUnset:
		if corr > 0 {
			mg.mode = genModeCorr
			k = corr
		} else if topo > 0 && topo <= maxUnsaturatedTopoLevel {
			mg.mode = genModeTopo
			k = uint64(topo)
		} else {
			return 0, false, nil
		}
	case genModeCorr:
		if corr == 0 {
			return 0, false, nil
		}
		k = corr
	case genModeTopo:
		if topo == 0 || topo > maxUnsaturatedTopoLevel {
			return 0, false, nil
		}
		k = uint64(topo)
	}
	mg.keys[cid] = k
	return k, true, nil
}

func promisorErrSentinel(err error) error {
	if _, ok := isPromisedErr(err, object.ID{}); ok {
		return err
	}
	return errors.New("not promised")
}

// AncestorSet maintains a set of commits and all of their visible ancestors,
// expanding ancestor frontiers lazily via [GraphAccelerator] generation bounds
// when sound and falling back transparently to full topology expansion when
// shallow boundaries, promisors, overrides, or ungraphed commits apply.
type AncestorSet struct {
	inner *lazyAncestorSet
}

// NewAncestorSet constructs a lazy [AncestorSet] bound to t. When excluded is
// true, discovered absent promised cuts record Excluded rather than Started.
func (t *GraphTracker) NewAncestorSet(excluded bool) *AncestorSet {
	if t == nil {
		panic("revision: nil *GraphTracker is misuse")
	}
	return &AncestorSet{inner: newLazyAncestorSet(t.ensureInner(), excluded)}
}

// Add seeds commits and their visible ancestors into s.
func (s *AncestorSet) Add(ctx context.Context, commits ...object.Commit) error {
	if s == nil || s.inner == nil {
		panic("revision: nil *AncestorSet is misuse")
	}
	assertContext(ctx)
	if err := validateCommitsInput(commits...); err != nil {
		return err
	}
	return s.inner.add(ctx, commits...)
}

// Contains reports whether c belongs to the visible ancestry of any commit
// added to s.
func (s *AncestorSet) Contains(ctx context.Context, c object.Commit) (bool, error) {
	if s == nil || s.inner == nil {
		panic("revision: nil *AncestorSet is misuse")
	}
	assertContext(ctx)
	if err := validateCommitArg(c, nil); err != nil {
		return false, err
	}
	return s.inner.contains(ctx, c)
}

type lazyAncestorSet struct {
	g            *graphTracker
	excluded     bool
	members      map[object.ID]struct{}
	seedVisible  map[object.ID]struct{}
	mg           *monotoneGen
	mgFailed     bool
	fullExpanded bool
	pq           *commitPrioQueue
}

func newLazyAncestorSet(g *graphTracker, excluded bool) *lazyAncestorSet {
	return &lazyAncestorSet{
		g:           g,
		excluded:    excluded,
		members:     make(map[object.ID]struct{}),
		seedVisible: make(map[object.ID]struct{}),
	}
}

func (s *lazyAncestorSet) drainPQ() []object.Commit {
	if s.pq == nil || s.pq.Len() == 0 {
		return nil
	}
	out := make([]object.Commit, 0, s.pq.Len())
	for {
		c, ok := s.pq.Get()
		if !ok {
			break
		}
		out = append(out, c)
	}
	return out
}

func (s *lazyAncestorSet) fallbackFull(ctx context.Context, frontier, pendingInputs []object.Commit) error {
	s.fullExpanded = true
	s.mgFailed = true
	seeds := make([]object.Commit, 0, len(frontier)+len(pendingInputs))
	seeds = append(seeds, frontier...)
	seeds = append(seeds, pendingInputs...)
	if len(seeds) == 0 {
		return nil
	}
	reached, err := expandAllReachable(ctx, s.g, seeds, !s.excluded, s.excluded)
	if err != nil {
		return err
	}
	for _, c := range pendingInputs {
		if _, vis := reached[c.ID()]; vis {
			s.seedVisible[c.ID()] = struct{}{}
		}
	}
	for id := range reached {
		s.members[id] = struct{}{}
	}
	return nil
}

func (s *lazyAncestorSet) add(ctx context.Context, commits ...object.Commit) error {
	if len(commits) == 0 {
		return nil
	}
	if !s.fullExpanded && s.mg == nil && !s.mgFailed {
		mg, ok, err := newMonotoneGen(ctx, s.g, commits...)
		if err != nil {
			return err
		}
		if ok {
			s.mg = mg
			s.pq = newCommitPrioQueue(func(a, b object.Commit) int {
				return cmp.Compare(mg.keys[b.ID()], mg.keys[a.ID()])
			})
		} else {
			s.mgFailed = true
			s.fullExpanded = true
		}
	}

	if s.fullExpanded {
		reached, err := expandAllReachable(ctx, s.g, commits, !s.excluded, s.excluded)
		if err != nil {
			return err
		}
		for _, c := range commits {
			if _, vis := reached[c.ID()]; vis {
				s.seedVisible[c.ID()] = struct{}{}
			}
		}
		for id := range reached {
			s.members[id] = struct{}{}
		}
		return nil
	}

	for idx, c := range commits {
		cid := c.ID()
		parents, present, err := s.g.expandCommitTopology(ctx, c, !s.excluded, s.excluded, false, true)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		s.seedVisible[cid] = struct{}{}
		if _, already := s.members[cid]; already {
			continue
		}
		s.members[cid] = struct{}{}

		ck, ok, err := s.mg.keyOf(ctx, c)
		if err != nil {
			return err
		}
		if !ok {
			rem := append(s.drainPQ(), parents...)
			return s.fallbackFull(ctx, rem, commits[idx+1:])
		}
		for _, p := range parents {
			pid := p.ID()
			pPres, err := s.g.probeCommitPresent(ctx, p, !s.excluded, s.excluded)
			if err != nil {
				return err
			}
			if !pPres {
				continue
			}
			pk, pOK, err := s.mg.keyOf(ctx, p)
			if err != nil {
				return err
			}
			if !pOK || pk >= ck {
				rem := append(s.drainPQ(), parents...)
				return s.fallbackFull(ctx, rem, commits[idx+1:])
			}
			if _, seen := s.members[pid]; !seen {
				s.members[pid] = struct{}{}
				s.pq.Put(p)
			}
		}
	}
	return nil
}

func (s *lazyAncestorSet) contains(ctx context.Context, target object.Commit) (bool, error) {
	tid := target.ID()
	if _, ok := s.members[tid]; ok {
		return true, nil
	}
	if s.fullExpanded || s.pq == nil || s.pq.Len() == 0 {
		return false, nil
	}
	tk, ok, err := s.mg.keyOf(ctx, target)
	if err != nil {
		return false, err
	}
	if !ok {
		if err := s.fallbackFull(ctx, s.drainPQ(), nil); err != nil {
			return false, err
		}
		_, hit := s.members[tid]
		return hit, nil
	}

	for s.pq.Len() > 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		top, _ := s.pq.Peek()
		if s.mg.keys[top.ID()] <= tk {
			break
		}
		cur, _ := s.pq.Get()
		ck := s.mg.keys[cur.ID()]
		parents, present, err := s.g.expandCommitTopology(ctx, cur, !s.excluded, s.excluded, false, true)
		if err != nil {
			return false, err
		}
		if !present {
			continue
		}
		for _, p := range parents {
			pid := p.ID()
			pPres, err := s.g.probeCommitPresent(ctx, p, !s.excluded, s.excluded)
			if err != nil {
				return false, err
			}
			if !pPres {
				continue
			}
			pk, pOK, err := s.mg.keyOf(ctx, p)
			if err != nil {
				return false, err
			}
			if !pOK || pk >= ck {
				rem := append(s.drainPQ(), parents...)
				if err := s.fallbackFull(ctx, rem, nil); err != nil {
					return false, err
				}
				_, hit := s.members[tid]
				return hit, nil
			}
			if _, seen := s.members[pid]; !seen {
				s.members[pid] = struct{}{}
				s.pq.Put(p)
			}
		}
		if _, hit := s.members[tid]; hit {
			return true, nil
		}
	}
	_, hit := s.members[tid]
	return hit, nil
}

// maximalElementsTopology computes the maximal (best) commits in candidateSet
// over the acyclic read subgraph recorded in g, using only topology in O(|V|+|E|).
func maximalElementsTopology(g *graphTracker, candidateSet map[object.ID]struct{}) []object.Commit {
	if len(candidateSet) == 0 {
		return nil
	}
	strictAnc := make(map[object.ID]struct{})
	var queue []object.ID
	for cid := range candidateSet {
		for _, pid := range g.adj[cid] {
			if !g.isActiveNeighbor(cid, pid) {
				continue
			}
			if _, seen := strictAnc[pid]; !seen {
				strictAnc[pid] = struct{}{}
				queue = append(queue, pid)
			}
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, nxt := range g.adj[cur] {
			if !g.isActiveNeighbor(cur, nxt) {
				continue
			}
			if _, seen := strictAnc[nxt]; !seen {
				strictAnc[nxt] = struct{}{}
				queue = append(queue, nxt)
			}
		}
	}

	var bestIDs []object.ID
	for cid := range candidateSet {
		if _, dominated := strictAnc[cid]; !dominated {
			bestIDs = append(bestIDs, cid)
		}
	}
	object.SortIDs(bestIDs)
	out := make([]object.Commit, len(bestIDs))
	for i, id := range bestIDs {
		out[i] = g.commitsByID[id]
	}
	return out
}

// IsAncestor reports whether ancestor is reachable from descendant (including
// ancestor == descendant when visible) using topology alone (Commit.Parents).
func IsAncestor(ctx context.Context, ancestor, descendant object.Commit) (AncestryResult, error) {
	assertContext(ctx)
	if err := validateCommitsInput(ancestor, descendant); err != nil {
		return AncestryResult{}, err
	}
	ctx = shallow.WithQueryCache(ctx)
	g := newGraphTracker()
	if err := inspectAllReaders(ctx, g, ancestor, descendant); err != nil {
		return AncestryResult{}, err
	}

	// Verify ancestor exists (and check self-loop if ancestor == descendant)
	// without eagerly expanding ancestor's unvisited history.
	if ancestor.ID() == descendant.ID() {
		_, present, err := g.expandCommitTopology(ctx, ancestor, true, false, false, true)
		if err != nil {
			return AncestryResult{}, err
		}
		return AncestryResult{
			IsAncestor:   present,
			Shallow:      g.shallow,
			PromisedCuts: g.promisedCuts(),
		}, nil
	}

	rawAncParents, ancPresent, err := g.loadRawParents(ctx, ancestor, true, false)
	if err != nil {
		return AncestryResult{}, err
	}
	if !ancPresent {
		if _, err := expandAllReachable(ctx, g, []object.Commit{descendant}, true, false); err != nil {
			return AncestryResult{}, err
		}
		return AncestryResult{
			IsAncestor:   false,
			Shallow:      g.shallow,
			PromisedCuts: g.promisedCuts(),
		}, nil
	}
	// Check immediate self-loop on ancestor since ancestor's parents were read.
	ancEdges := make([]object.ID, 0, len(rawAncParents))
	for _, p := range rawAncParents {
		ancEdges = append(ancEdges, p.ID())
	}
	if err := g.recordReadVertex(ancestor.ID(), ancEdges, true); err != nil {
		return AncestryResult{}, err
	}

	// Optional generation-number cutoff when allowed by both ancestor's and
	// descendant's non-shallow reader chains sharing the same accelerator.
	var (
		hasAncGen bool
		ancGen    uint32
		ancCorr   uint64
		ancAccel  GraphAccelerator
	)
	if !g.shallow {
		ancInfo, aErr := g.inspectCommitReader(ctx, ancestor)
		if aErr != nil {
			return AncestryResult{}, object.AttachSourceErrorID(ancestor.ID(), aErr)
		}
		descInfo, dErr := g.inspectCommitReader(ctx, descendant)
		if dErr != nil {
			return AncestryResult{}, object.AttachSourceErrorID(descendant.ID(), dErr)
		}
		if ancInfo.allowGeneration && descInfo.allowGeneration && sameComparableAccel(ancInfo.accel, descInfo.accel) {
			gen, corr, ok, gErr := ancInfo.accel.CommitGeneration(ctx, ancestor.ID())
			if gErr != nil {
				return AncestryResult{}, object.AttachSourceErrorID(ancestor.ID(), gErr)
			}
			if ok && (gen > 0 || corr > 0) {
				hasAncGen = true
				ancGen = gen
				ancCorr = corr
				ancAccel = ancInfo.accel
			}
		}
	}

	type genRank struct {
		corr uint64
		gen  uint32
	}
	var ranks map[object.ID]genRank
	checkBelowAnc := func(c object.Commit) (bool, error) {
		if !hasAncGen || g.shallow {
			return false, nil
		}
		cid := c.ID()
		if r, have := ranks[cid]; have {
			if ancCorr > 0 && r.corr > 0 {
				return r.corr < ancCorr, nil
			}
			if ancGen > 0 && r.gen > 0 {
				return r.gen < ancGen, nil
			}
			return false, nil
		}
		curInfo, iErr := g.inspectCommitReader(ctx, c)
		if iErr != nil {
			return false, object.AttachSourceErrorID(cid, iErr)
		}
		if !curInfo.allowGeneration || !sameComparableAccel(ancAccel, curInfo.accel) {
			return false, nil
		}
		curGen, curCorr, ok, gErr := curInfo.accel.CommitGeneration(ctx, cid)
		if gErr != nil {
			return false, object.AttachSourceErrorID(cid, gErr)
		}
		if !ok {
			return false, nil
		}
		if ranks == nil {
			ranks = make(map[object.ID]genRank, 8)
		}
		ranks[cid] = genRank{corr: curCorr, gen: curGen}
		if ancCorr > 0 && curCorr > 0 {
			return curCorr < ancCorr, nil
		}
		if ancGen > 0 && curGen > 0 {
			return curGen < ancGen, nil
		}
		return false, nil
	}

	targetID := ancestor.ID()
	visited := make(map[object.ID]struct{})
	enqueued := map[object.ID]struct{}{descendant.ID(): {}}

	if hasAncGen && !g.shallow {
		// Verify descendant exists and has no self-loop before checking cutoff.
		descParents, descPres, err := g.expandCommitTopology(ctx, descendant, true, false, false, true)
		if err != nil {
			return AncestryResult{}, err
		}
		if !descPres {
			return AncestryResult{
				IsAncestor:   false,
				Shallow:      g.shallow,
				PromisedCuts: g.promisedCuts(),
			}, nil
		}
		visited[descendant.ID()] = struct{}{}
		below, err := checkBelowAnc(descendant)
		if err != nil {
			return AncestryResult{}, err
		}
		if below {
			return AncestryResult{
				IsAncestor:   false,
				Shallow:      g.shallow,
				PromisedCuts: g.promisedCuts(),
			}, nil
		}
		pq := newCommitPrioQueue(func(a, b object.Commit) int {
			ra, rb := ranks[a.ID()], ranks[b.ID()]
			if ra.corr != rb.corr {
				return cmp.Compare(rb.corr, ra.corr)
			}
			return cmp.Compare(rb.gen, ra.gen)
		})
		enqueueParent := func(p object.Commit) (bool, error) {
			pid := p.ID()
			if _, done := visited[pid]; done {
				return false, nil
			}
			if pid == targetID {
				_, pPres, err := g.expandCommitTopology(ctx, p, true, false, false, true)
				if err != nil {
					return false, err
				}
				if pPres {
					return true, nil
				}
				return false, nil
			}
			if _, dup := enqueued[pid]; dup {
				return false, nil
			}
			enqueued[pid] = struct{}{}
			pPres, err := g.probeCommitPresent(ctx, p, true, false)
			if err != nil {
				return false, err
			}
			if !pPres {
				return false, nil
			}
			belowP, err := checkBelowAnc(p)
			if err != nil {
				return false, err
			}
			if belowP {
				return false, nil
			}
			pq.Put(p)
			return false, nil
		}
		for _, p := range descParents {
			found, err := enqueueParent(p)
			if err != nil {
				return AncestryResult{}, err
			}
			if found {
				return AncestryResult{
					IsAncestor:   true,
					Shallow:      g.shallow,
					PromisedCuts: g.promisedCuts(),
				}, nil
			}
		}
		for pq.Len() > 0 {
			cur, _ := pq.Get()
			cid := cur.ID()
			if _, done := visited[cid]; done {
				continue
			}
			parents, present, err := g.expandCommitTopology(ctx, cur, true, false, false, true)
			if err != nil {
				return AncestryResult{}, err
			}
			if !present {
				continue
			}
			visited[cid] = struct{}{}
			if cid == targetID {
				return AncestryResult{
					IsAncestor:   true,
					Shallow:      g.shallow,
					PromisedCuts: g.promisedCuts(),
				}, nil
			}
			belowC, err := checkBelowAnc(cur)
			if err != nil {
				return AncestryResult{}, err
			}
			if belowC {
				continue
			}
			for _, p := range parents {
				found, err := enqueueParent(p)
				if err != nil {
					return AncestryResult{}, err
				}
				if found {
					return AncestryResult{
						IsAncestor:   true,
						Shallow:      g.shallow,
						PromisedCuts: g.promisedCuts(),
					}, nil
				}
			}
		}
		return AncestryResult{
			IsAncestor:   false,
			Shallow:      g.shallow,
			PromisedCuts: g.promisedCuts(),
		}, nil
	}

	queue := []object.Commit{descendant}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		queue[head] = nil
		cid := cur.ID()
		if _, done := visited[cid]; done {
			continue
		}
		parents, present, err := g.expandCommitTopology(ctx, cur, true, false, false, true)
		if err != nil {
			return AncestryResult{}, err
		}
		if !present {
			continue
		}
		visited[cid] = struct{}{}
		if cid == targetID {
			return AncestryResult{
				IsAncestor:   true,
				Shallow:      g.shallow,
				PromisedCuts: g.promisedCuts(),
			}, nil
		}
		for _, p := range parents {
			pid := p.ID()
			if _, done := visited[pid]; done {
				continue
			}
			if _, dup := enqueued[pid]; dup {
				continue
			}
			enqueued[pid] = struct{}{}
			queue = append(queue, p)
		}
	}

	return AncestryResult{
		IsAncestor:   false,
		Shallow:      g.shallow,
		PromisedCuts: g.promisedCuts(),
	}, nil
}

// AheadBehind returns the exact set cardinalities |ancestors(a) \ ancestors(b)|
// and |ancestors(b) \ ancestors(a)| using topology alone (Commit.Parents), free
// of timestamp heuristics or bounded-step exclusion cutoffs.
func AheadBehind(ctx context.Context, a, b object.Commit) (AheadBehindResult, error) {
	assertContext(ctx)
	if err := validateCommitsInput(a, b); err != nil {
		return AheadBehindResult{}, err
	}
	ctx = shallow.WithQueryCache(ctx)
	g := newGraphTracker()
	if err := inspectAllReaders(ctx, g, a, b); err != nil {
		return AheadBehindResult{}, err
	}
	if a.ID() == b.ID() {
		if _, _, err := g.expandCommitTopology(ctx, a, true, false, false, true); err != nil {
			return AheadBehindResult{}, err
		}
		return AheadBehindResult{
			Ahead:        0,
			Behind:       0,
			Shallow:      g.shallow,
			PromisedCuts: g.promisedCuts(),
		}, nil
	}
	if mg, ok, err := newMonotoneGen(ctx, g, a, b); err != nil {
		return AheadBehindResult{}, err
	} else if ok {
		ahead, behind, handled, aErr := aheadBehindAccelerated(ctx, g, mg, a, b)
		if aErr != nil {
			return AheadBehindResult{}, aErr
		}
		if handled {
			return AheadBehindResult{
				Ahead:        ahead,
				Behind:       behind,
				Shallow:      g.shallow,
				PromisedCuts: g.promisedCuts(),
			}, nil
		}
	}
	ancA, err := expandAllReachable(ctx, g, []object.Commit{a}, true, false)
	if err != nil {
		return AheadBehindResult{}, err
	}
	ancB, err := expandAllReachable(ctx, g, []object.Commit{b}, true, false)
	if err != nil {
		return AheadBehindResult{}, err
	}
	ahead := 0
	for id := range ancA {
		if _, inB := ancB[id]; !inB {
			ahead++
		}
	}
	behind := 0
	for id := range ancB {
		if _, inA := ancA[id]; !inA {
			behind++
		}
	}
	return AheadBehindResult{
		Ahead:        ahead,
		Behind:       behind,
		Shallow:      g.shallow,
		PromisedCuts: g.promisedCuts(),
	}, nil
}

func aheadBehindAccelerated(
	ctx context.Context,
	g *graphTracker,
	mg *monotoneGen,
	a, b object.Commit,
) (ahead, behind int, handled bool, err error) {
	_, aPres, err := g.expandCommitTopology(ctx, a, true, false, false, true)
	if err != nil {
		return 0, 0, false, err
	}
	_, bPres, err := g.expandCommitTopology(ctx, b, true, false, false, true)
	if err != nil {
		return 0, 0, false, err
	}
	if !aPres && !bPres {
		return 0, 0, true, nil
	}
	if !aPres || !bPres {
		return 0, 0, false, nil
	}
	if _, okA, err := mg.keyOf(ctx, a); err != nil || !okA {
		return 0, 0, false, err
	}
	if _, okB, err := mg.keyOf(ctx, b); err != nil || !okB {
		return 0, 0, false, err
	}

	flagsMap := make(map[object.ID]uint8, 16)
	var only1Count, only2Count int
	updateBucket := func(fl uint8, delta int) {
		switch fl & (paintParent1 | paintParent2) {
		case paintParent1:
			only1Count += delta
		case paintParent2:
			only2Count += delta
		}
	}

	pq := newCommitPrioQueue(func(x, y object.Commit) int {
		return cmp.Compare(mg.keys[y.ID()], mg.keys[x.ID()])
	})
	put := func(c object.Commit, addFlags uint8) {
		id := c.ID()
		oldFlags := flagsMap[id]
		newFlags := oldFlags | addFlags
		if newFlags == oldFlags {
			return
		}
		if oldFlags&paintQueued != 0 {
			updateBucket(oldFlags, -1)
			flagsMap[id] = newFlags
			updateBucket(newFlags, 1)
			return
		}
		newFlags |= paintQueued
		flagsMap[id] = newFlags
		pq.Put(c)
		updateBucket(newFlags, 1)
	}

	put(a, paintParent1)
	put(b, paintParent2)

	for only1Count > 0 || only2Count > 0 {
		if err := ctx.Err(); err != nil {
			return 0, 0, false, err
		}
		cur, ok := pq.Get()
		if !ok {
			break
		}
		cid := cur.ID()
		fl := flagsMap[cid] &^ paintQueued
		flagsMap[cid] = fl
		updateBucket(fl, -1)

		ck := mg.keys[cid]
		prop := fl & (paintParent1 | paintParent2)
		parents, pres, err := g.expandCommitTopology(ctx, cur, true, false, false, true)
		if err != nil {
			return 0, 0, false, err
		}
		if !pres {
			return 0, 0, false, nil
		}
		for _, p := range parents {
			pPres, err := g.probeCommitPresent(ctx, p, true, false)
			if err != nil {
				return 0, 0, false, err
			}
			if !pPres {
				return 0, 0, false, nil
			}
			pk, pOK, err := mg.keyOf(ctx, p)
			if err != nil {
				return 0, 0, false, err
			}
			if !pOK || pk >= ck {
				return 0, 0, false, nil
			}
			put(p, prop)
		}
	}

	for _, fl := range flagsMap {
		switch fl & (paintParent1 | paintParent2) {
		case paintParent1:
			ahead++
		case paintParent2:
			behind++
		}
	}
	return ahead, behind, true, nil
}

// Independent returns the distinct supplied commits not reachable from any
// other distinct supplied commit, retaining first-occurrence input order and
// reading only Commit.Parents.
func Independent(ctx context.Context, tips ...object.Commit) (IndependentResult, error) {
	assertContext(ctx)
	if err := validateCommitsInput(tips...); err != nil {
		return IndependentResult{}, err
	}
	ctx = shallow.WithQueryCache(ctx)
	g := newGraphTracker()
	if err := inspectAllReaders(ctx, g, tips...); err != nil {
		return IndependentResult{}, err
	}
	if len(tips) == 0 {
		return IndependentResult{Shallow: g.shallow}, nil
	}

	var unique []object.Commit
	seenInput := make(map[object.ID]struct{}, len(tips))
	for _, t := range tips {
		tid := t.ID()
		if _, dup := seenInput[tid]; dup {
			continue
		}
		seenInput[tid] = struct{}{}
		unique = append(unique, t)
	}

	if len(unique) == 1 && !g.hasActivePromisor {
		_, present, err := g.expandCommitTopology(ctx, unique[0], true, false, false, true)
		if err != nil {
			return IndependentResult{}, err
		}
		var out []object.Commit
		if present {
			out = []object.Commit{unique[0]}
		}
		return IndependentResult{
			Commits:      out,
			Shallow:      g.shallow,
			PromisedCuts: g.promisedCuts(),
		}, nil
	}

	if mg, ok, err := newMonotoneGen(ctx, g, unique...); err != nil {
		return IndependentResult{}, err
	} else if ok {
		out, handled, iErr := independentAccelerated(ctx, g, mg, unique)
		if iErr != nil {
			return IndependentResult{}, iErr
		}
		if handled {
			return IndependentResult{
				Commits:      out,
				Shallow:      g.shallow,
				PromisedCuts: g.promisedCuts(),
			}, nil
		}
	}

	reached, err := expandAllReachable(ctx, g, unique, true, false)
	if err != nil {
		return IndependentResult{}, err
	}

	// Any commit reachable from a parent of any visible tip is a strict
	// ancestor of that tip (since G_read is verified acyclic).
	strictAnc := make(map[object.ID]struct{})
	var queue []object.ID
	for _, t := range unique {
		tid := t.ID()
		if _, ok := reached[tid]; !ok {
			continue
		}
		for _, pid := range g.adj[tid] {
			if !g.isActiveNeighbor(tid, pid) {
				continue
			}
			if _, seen := strictAnc[pid]; !seen {
				strictAnc[pid] = struct{}{}
				queue = append(queue, pid)
			}
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, nxt := range g.adj[cur] {
			if !g.isActiveNeighbor(cur, nxt) {
				continue
			}
			if _, seen := strictAnc[nxt]; !seen {
				strictAnc[nxt] = struct{}{}
				queue = append(queue, nxt)
			}
		}
	}

	out := make([]object.Commit, 0, len(unique))
	for _, t := range unique {
		tid := t.ID()
		if _, visible := reached[tid]; !visible {
			continue
		}
		if _, dominated := strictAnc[tid]; !dominated {
			out = append(out, t)
		}
	}
	return IndependentResult{
		Commits:      out,
		Shallow:      g.shallow,
		PromisedCuts: g.promisedCuts(),
	}, nil
}

func independentAccelerated(
	ctx context.Context,
	g *graphTracker,
	mg *monotoneGen,
	unique []object.Commit,
) ([]object.Commit, bool, error) {
	tipParents := make([][]object.Commit, len(unique))
	visibleTips := make([]object.Commit, 0, len(unique))
	for i, t := range unique {
		ps, pres, err := g.expandCommitTopology(ctx, t, true, false, false, true)
		if err != nil {
			return nil, false, err
		}
		if !pres {
			return nil, false, nil
		}
		if _, ok, err := mg.keyOf(ctx, t); err != nil || !ok {
			return nil, false, err
		}
		tipParents[i] = ps
		visibleTips = append(visibleTips, t)
	}
	if len(visibleTips) <= 1 {
		return visibleTips, true, nil
	}

	strictAnc := make(map[object.ID]struct{}, len(visibleTips)*4)
	enqueued := make(map[object.ID]struct{}, len(visibleTips)*4)
	minUndominatedKey := func() (uint64, bool) {
		var minK uint64
		has := false
		for _, t := range visibleTips {
			tid := t.ID()
			if _, dom := strictAnc[tid]; dom {
				continue
			}
			tk := mg.keys[tid]
			if !has || tk < minK {
				minK = tk
				has = true
			}
		}
		return minK, has
	}

	pq := newCommitPrioQueue(func(a, b object.Commit) int {
		return cmp.Compare(mg.keys[b.ID()], mg.keys[a.ID()])
	})

	for i, t := range unique {
		tk := mg.keys[t.ID()]
		for _, p := range tipParents[i] {
			pid := p.ID()
			pPres, err := g.probeCommitPresent(ctx, p, true, false)
			if err != nil {
				return nil, false, err
			}
			if !pPres {
				return nil, false, nil
			}
			pk, pOK, err := mg.keyOf(ctx, p)
			if err != nil {
				return nil, false, err
			}
			if !pOK || pk >= tk {
				return nil, false, nil
			}
			strictAnc[pid] = struct{}{}
			if minK, ok := minUndominatedKey(); ok && pk > minK {
				if _, seen := enqueued[pid]; !seen {
					enqueued[pid] = struct{}{}
					pq.Put(p)
				}
			}
		}
	}

	for pq.Len() > 0 {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		minK, hasUndom := minUndominatedKey()
		if !hasUndom {
			break
		}
		cur, _ := pq.Get()
		ck := mg.keys[cur.ID()]
		if ck <= minK {
			break
		}
		ps, pres, err := g.expandCommitTopology(ctx, cur, true, false, false, true)
		if err != nil {
			return nil, false, err
		}
		if !pres {
			return nil, false, nil
		}
		for _, p := range ps {
			pid := p.ID()
			pPres, err := g.probeCommitPresent(ctx, p, true, false)
			if err != nil {
				return nil, false, err
			}
			if !pPres {
				return nil, false, nil
			}
			pk, pOK, err := mg.keyOf(ctx, p)
			if err != nil {
				return nil, false, err
			}
			if !pOK || pk >= ck {
				return nil, false, nil
			}
			strictAnc[pid] = struct{}{}
			if curMinK, ok := minUndominatedKey(); ok && pk > curMinK {
				if _, seen := enqueued[pid]; !seen {
					enqueued[pid] = struct{}{}
					pq.Put(p)
				}
			}
		}
	}

	out := make([]object.Commit, 0, len(visibleTips))
	for _, t := range visibleTips {
		if _, dom := strictAnc[t.ID()]; !dom {
			out = append(out, t)
		}
	}
	return out, true, nil
}

// UnorderedMergeBases returns all best common ancestors of a and b using
// topology alone (Commit.Parents), without reading commit timestamps or trees.
func UnorderedMergeBases(ctx context.Context, a, b object.Commit) (MergeBasesResult, error) {
	return UnorderedMergeBasesMany(ctx, a, b)
}

// UnorderedMergeBasesMany returns all best elements of ancestors(one) ∩
// (⋃_{t in twos} ancestors(t)) using topology alone (Commit.Parents). When
// twos is empty, it returns [one] if visible or empty if one is promised-absent.
func UnorderedMergeBasesMany(ctx context.Context, one object.Commit, twos ...object.Commit) (MergeBasesResult, error) {
	assertContext(ctx)
	all := make([]object.Commit, 0, 1+len(twos))
	all = append(all, one)
	all = append(all, twos...)
	if err := validateCommitsInput(all...); err != nil {
		return MergeBasesResult{}, err
	}
	ctx = shallow.WithQueryCache(ctx)
	g := newGraphTracker()
	if err := inspectAllReaders(ctx, g, all...); err != nil {
		return MergeBasesResult{}, err
	}
	bases, err := unorderedMergeBasesWithTracker(ctx, g, one, twos)
	if err != nil {
		return MergeBasesResult{}, err
	}
	return MergeBasesResult{
		Bases:        bases,
		Shallow:      g.shallow,
		PromisedCuts: g.promisedCuts(),
	}, nil
}

func unorderedMergeBasesWithTracker(
	ctx context.Context,
	g *graphTracker,
	one object.Commit,
	twos []object.Commit,
) ([]object.Commit, error) {
	if len(twos) == 0 {
		_, present, err := g.expandCommitTopology(ctx, one, true, false, false, true)
		if err != nil {
			return nil, err
		}
		if !present {
			return nil, nil
		}
		return []object.Commit{one}, nil
	}

	all := make([]object.Commit, 0, 1+len(twos))
	all = append(all, one)
	all = append(all, twos...)
	if mg, ok, err := newMonotoneGen(ctx, g, all...); err != nil {
		return nil, err
	} else if ok {
		bases, handled, mErr := unorderedMergeBasesAccelerated(ctx, g, mg, one, twos)
		if mErr != nil {
			return nil, mErr
		}
		if handled {
			return bases, nil
		}
	}

	ancOne, err := expandAllReachable(ctx, g, []object.Commit{one}, true, false)
	if err != nil {
		return nil, err
	}
	ancTwos, err := expandAllReachable(ctx, g, twos, true, false)
	if err != nil {
		return nil, err
	}
	common := make(map[object.ID]struct{})
	for id := range ancOne {
		if _, ok := ancTwos[id]; ok {
			common[id] = struct{}{}
		}
	}
	return maximalElementsTopology(g, common), nil
}

func unorderedMergeBasesAccelerated(
	ctx context.Context,
	g *graphTracker,
	mg *monotoneGen,
	one object.Commit,
	twos []object.Commit,
) ([]object.Commit, bool, error) {
	_, onePres, err := g.expandCommitTopology(ctx, one, true, false, false, true)
	if err != nil {
		return nil, false, err
	}
	if !onePres {
		return nil, false, nil
	}
	if _, okOne, err := mg.keyOf(ctx, one); err != nil || !okOne {
		return nil, false, err
	}

	sameAsOne := false
	for _, t := range twos {
		_, tPres, err := g.expandCommitTopology(ctx, t, true, false, false, true)
		if err != nil {
			return nil, false, err
		}
		if !tPres {
			return nil, false, nil
		}
		if _, okT, err := mg.keyOf(ctx, t); err != nil || !okT {
			return nil, false, err
		}
		if t.ID() == one.ID() {
			sameAsOne = true
		}
	}
	if sameAsOne {
		return []object.Commit{one}, true, nil
	}

	flagsMap := make(map[object.ID]uint8, 16)
	var p1Count, p2Count, candCount int
	updateBucket := func(fl uint8, delta int) {
		switch fl & (paintParent1 | paintParent2 | paintStale) {
		case paintParent1:
			p1Count += delta
		case paintParent2:
			p2Count += delta
		case paintParent1 | paintParent2:
			candCount += delta
		}
	}

	pq := newCommitPrioQueue(func(a, b object.Commit) int {
		return cmp.Compare(mg.keys[b.ID()], mg.keys[a.ID()])
	})
	put := func(c object.Commit, addFlags uint8) {
		id := c.ID()
		oldFlags := flagsMap[id]
		newFlags := oldFlags | addFlags
		if newFlags == oldFlags {
			return
		}
		if oldFlags&paintQueued != 0 {
			updateBucket(oldFlags, -1)
			flagsMap[id] = newFlags
			updateBucket(newFlags, 1)
			return
		}
		newFlags |= paintQueued
		flagsMap[id] = newFlags
		pq.Put(c)
		updateBucket(newFlags, 1)
	}

	put(one, paintParent1)
	for _, t := range twos {
		put(t, paintParent2)
	}

	var baseIDs []object.ID
	for p1Count > 0 || p2Count > 0 || candCount > 0 {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		cur, ok := pq.Get()
		if !ok {
			break
		}
		cid := cur.ID()
		fl := flagsMap[cid] &^ paintQueued
		flagsMap[cid] = fl
		updateBucket(fl, -1)

		prop := fl & (paintParent1 | paintParent2 | paintStale)
		if prop == (paintParent1 | paintParent2) {
			if flagsMap[cid]&paintResult == 0 {
				flagsMap[cid] |= paintResult
				baseIDs = append(baseIDs, cid)
			}
			prop |= paintStale
		}

		ck := mg.keys[cid]
		parents, pres, err := g.expandCommitTopology(ctx, cur, true, false, false, true)
		if err != nil {
			return nil, false, err
		}
		if !pres {
			return nil, false, nil
		}
		for _, p := range parents {
			pPres, err := g.probeCommitPresent(ctx, p, true, false)
			if err != nil {
				return nil, false, err
			}
			if !pPres {
				return nil, false, nil
			}
			pk, pOK, err := mg.keyOf(ctx, p)
			if err != nil {
				return nil, false, err
			}
			if !pOK || pk >= ck {
				return nil, false, nil
			}
			put(p, prop)
		}
	}

	if len(baseIDs) == 0 {
		return nil, true, nil
	}
	object.SortIDs(baseIDs)
	out := make([]object.Commit, len(baseIDs))
	for i, id := range baseIDs {
		out[i] = g.commitsByID[id]
	}
	return out, true, nil
}

// UnorderedOctopusMergeBases returns all best common ancestors of every commit
// in tips using topology alone (Commit.Parents).
func UnorderedOctopusMergeBases(ctx context.Context, tips ...object.Commit) (MergeBasesResult, error) {
	assertContext(ctx)
	if err := validateCommitsInput(tips...); err != nil {
		return MergeBasesResult{}, err
	}
	ctx = shallow.WithQueryCache(ctx)
	g := newGraphTracker()
	if err := inspectAllReaders(ctx, g, tips...); err != nil {
		return MergeBasesResult{}, err
	}
	if len(tips) == 0 {
		return MergeBasesResult{Shallow: g.shallow}, nil
	}
	if len(tips) == 1 {
		_, present, err := g.expandCommitTopology(ctx, tips[0], true, false, false, true)
		if err != nil {
			return MergeBasesResult{}, err
		}
		var bases []object.Commit
		if present {
			bases = []object.Commit{tips[0]}
		}
		return MergeBasesResult{
			Bases:        bases,
			Shallow:      g.shallow,
			PromisedCuts: g.promisedCuts(),
		}, nil
	}

	if !g.shallow && !g.hasActivePromisor {
		allPresent := true
		for _, tip := range tips {
			_, pres, err := g.expandCommitTopology(ctx, tip, true, false, false, true)
			if err != nil {
				return MergeBasesResult{}, err
			}
			if !pres {
				allPresent = false
			}
		}
		if !allPresent {
			return MergeBasesResult{
				Shallow:      g.shallow,
				PromisedCuts: g.promisedCuts(),
			}, nil
		}
		current := []object.Commit{tips[0]}
		for i := 1; i < len(tips) && len(current) > 0; i++ {
			var err error
			current, err = unorderedMergeBasesWithTracker(ctx, g, tips[i], current)
			if err != nil {
				return MergeBasesResult{}, err
			}
		}
		return MergeBasesResult{
			Bases:        current,
			Shallow:      g.shallow,
			PromisedCuts: g.promisedCuts(),
		}, nil
	}

	var common map[object.ID]struct{}
	for i, tip := range tips {
		anc, err := expandAllReachable(ctx, g, []object.Commit{tip}, true, false)
		if err != nil {
			return MergeBasesResult{}, err
		}
		if i == 0 {
			common = anc
			continue
		}
		for id := range common {
			if _, ok := anc[id]; !ok {
				delete(common, id)
			}
		}
	}
	return MergeBasesResult{
		Bases:        maximalElementsTopology(g, common),
		Shallow:      g.shallow,
		PromisedCuts: g.promisedCuts(),
	}, nil
}

const (
	paintParent1 uint8 = 1 << 0
	paintParent2 uint8 = 1 << 1
	paintStale   uint8 = 1 << 2
	paintResult  uint8 = 1 << 3
	paintQueued  uint8 = 1 << 4
)

// paintDownToCommon performs committer-date priority-queue ancestor painting
// from one against twos over g, preserving deterministic discovery order and
// committer-time tie-breaking.
func paintDownToCommon(
	ctx context.Context,
	g *graphTracker,
	one object.Commit,
	twos []object.Commit,
) ([]object.Commit, error) {
	if len(twos) == 0 {
		_, present, err := g.expandCommitTopology(ctx, one, true, false, false, true)
		if err != nil {
			return nil, err
		}
		if !present {
			return nil, nil
		}
		if _, _, err := g.getCommitterTime(ctx, one, true, false); err != nil {
			return nil, err
		}
		return []object.Commit{one}, nil
	}

	// Verify one and every twos[i] upfront so missing/corrupt tips are never
	// skipped, while filtering absent promised tips.
	_, onePresent, err := g.expandCommitTopology(ctx, one, true, false, false, true)
	if err != nil {
		return nil, err
	}
	if onePresent {
		_, onePresent, err = g.getCommitterTime(ctx, one, true, false)
		if err != nil {
			return nil, err
		}
	}

	visibleTwos := make([]object.Commit, 0, len(twos))
	sameAsOne := false
	for _, t := range twos {
		_, tPresent, err := g.expandCommitTopology(ctx, t, true, false, false, true)
		if err != nil {
			return nil, err
		}
		if !tPresent {
			continue
		}
		if _, tPresent, err = g.getCommitterTime(ctx, t, true, false); err != nil {
			return nil, err
		}
		if !tPresent {
			continue
		}
		if t.ID() == one.ID() {
			sameAsOne = true
		}
		visibleTwos = append(visibleTwos, t)
	}

	if !onePresent || len(visibleTwos) == 0 {
		return nil, nil
	}
	if sameAsOne {
		return []object.Commit{one}, nil
	}

	flagsMap := make(map[object.ID]uint8)
	var (
		p1Count   int
		p2Count   int
		candCount int
	)

	updateBucket := func(fl uint8, delta int) {
		switch fl & (paintParent1 | paintParent2 | paintStale) {
		case paintParent1:
			p1Count += delta
		case paintParent2:
			p2Count += delta
		case paintParent1 | paintParent2:
			candCount += delta
		}
	}

	pq := newCommitPrioQueue(func(a, b object.Commit) int {
		ta := g.committerTime[a.ID()]
		tb := g.committerTime[b.ID()]
		return cmp.Compare(tb, ta) // greatest committer time first
	})

	putCommit := func(c object.Commit, addFlags uint8) {
		id := c.ID()
		oldFlags := flagsMap[id]
		newFlags := oldFlags | addFlags
		flagsMap[id] = newFlags
		if oldFlags&paintQueued != 0 {
			updateBucket(oldFlags, -1)
			updateBucket(newFlags, 1)
		} else {
			newFlags |= paintQueued
			flagsMap[id] = newFlags
			pq.Put(c)
			updateBucket(newFlags, 1)
		}
	}

	getCommit := func() (object.Commit, bool) {
		c, ok := pq.Get()
		if !ok {
			return nil, false
		}
		id := c.ID()
		fl := flagsMap[id] &^ paintQueued
		flagsMap[id] = fl
		if candCount == 0 && p1Count == 0 && p2Count == 0 {
			return nil, false
		}
		updateBucket(fl, -1)
		return c, true
	}

	// Seed first argument before remaining arguments in caller order.
	putCommit(one, paintParent1)
	for _, t := range visibleTwos {
		putCommit(t, paintParent2)
	}

	var candidates []object.Commit
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur, ok := getCommit()
		if !ok {
			break
		}
		cid := cur.ID()
		fl := flagsMap[cid] & (paintParent1 | paintParent2 | paintStale)
		if fl == (paintParent1 | paintParent2) {
			if flagsMap[cid]&paintResult == 0 {
				flagsMap[cid] |= paintResult
				candidates = append(candidates, cur)
			}
			fl |= paintStale
		}

		parents, present, err := g.expandCommitTopology(ctx, cur, true, false, false, true)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		for _, p := range parents {
			pid := p.ID()
			if (flagsMap[pid] & fl) == fl {
				continue
			}
			_, pPresent, err := g.expandCommitTopology(ctx, p, true, false, false, true)
			if err != nil {
				return nil, err
			}
			if !pPresent {
				continue
			}
			_, tPresent, err := g.getCommitterTime(ctx, p, true, false)
			if err != nil {
				return nil, err
			}
			if !tPresent {
				continue
			}
			putCommit(p, fl)
		}
	}

	sortCommitsByDateDesc(g, candidates)
	filtered := candidates[:0]
	for _, c := range candidates {
		if flagsMap[c.ID()]&paintStale == 0 {
			filtered = append(filtered, c)
		}
	}
	sortCommitsByDateDesc(g, filtered)
	return filtered, nil
}

func sortCommitsByDateDesc(g *graphTracker, list []object.Commit) {
	slices.SortStableFunc(list, func(a, b object.Commit) int {
		return cmp.Compare(g.committerTime[b.ID()], g.committerTime[a.ID()])
	})
}

// removeRedundantOrdered removes any candidate reachable from another candidate
// while preserving surviving candidates' relative order.
func removeRedundantOrdered(
	ctx context.Context,
	g *graphTracker,
	list []object.Commit,
) ([]object.Commit, error) {
	if len(list) <= 1 {
		return list, nil
	}
	redundant := make([]bool, len(list))
	work := make([]object.Commit, 0, len(list)-1)
	workIdx := make([]int, 0, len(list)-1)

	for i := 0; i < len(list); i++ {
		if redundant[i] {
			continue
		}
		work = work[:0]
		workIdx = workIdx[:0]
		for j := 0; j < len(list); j++ {
			if i == j || redundant[j] {
				continue
			}
			work = append(work, list[j])
			workIdx = append(workIdx, j)
		}
		if len(work) == 0 {
			continue
		}
		iReachP2, workReachP1, err := checkPairwiseReachInPaint(ctx, g, list[i], work)
		if err != nil {
			return nil, err
		}
		if iReachP2 {
			redundant[i] = true
		}
		for k, reached := range workReachP1 {
			if reached {
				redundant[workIdx[k]] = true
			}
		}
	}

	out := make([]object.Commit, 0, len(list))
	for i, c := range list {
		if !redundant[i] {
			out = append(out, c)
		}
	}
	return out, nil
}

func checkPairwiseReachInPaint(
	ctx context.Context,
	g *graphTracker,
	one object.Commit,
	work []object.Commit,
) (onePaintedP2 bool, workPaintedP1 []bool, err error) {
	flagsMap := make(map[object.ID]uint8)
	var p1Count, p2Count, candCount int

	updateBucket := func(fl uint8, delta int) {
		switch fl & (paintParent1 | paintParent2 | paintStale) {
		case paintParent1:
			p1Count += delta
		case paintParent2:
			p2Count += delta
		case paintParent1 | paintParent2:
			candCount += delta
		}
	}

	pq := newCommitPrioQueue(func(a, b object.Commit) int {
		return cmp.Compare(g.committerTime[b.ID()], g.committerTime[a.ID()])
	})
	putCommit := func(c object.Commit, addFlags uint8) {
		id := c.ID()
		oldFlags := flagsMap[id]
		newFlags := oldFlags | addFlags
		flagsMap[id] = newFlags
		if oldFlags&paintQueued != 0 {
			updateBucket(oldFlags, -1)
			updateBucket(newFlags, 1)
		} else {
			newFlags |= paintQueued
			flagsMap[id] = newFlags
			pq.Put(c)
			updateBucket(newFlags, 1)
		}
	}
	getCommit := func() (object.Commit, bool) {
		c, ok := pq.Get()
		if !ok {
			return nil, false
		}
		id := c.ID()
		fl := flagsMap[id] &^ paintQueued
		flagsMap[id] = fl
		if candCount == 0 && p1Count == 0 && p2Count == 0 {
			return nil, false
		}
		updateBucket(fl, -1)
		return c, true
	}

	putCommit(one, paintParent1)
	for _, w := range work {
		putCommit(w, paintParent2)
	}

	for {
		if err := ctx.Err(); err != nil {
			return false, nil, err
		}
		cur, ok := getCommit()
		if !ok {
			break
		}
		cid := cur.ID()
		fl := flagsMap[cid] & (paintParent1 | paintParent2 | paintStale)
		if fl == (paintParent1 | paintParent2) {
			fl |= paintStale
		}
		parents, present, pErr := g.expandCommitTopology(ctx, cur, true, false, false, true)
		if pErr != nil {
			return false, nil, pErr
		}
		if !present {
			continue
		}
		for _, p := range parents {
			pid := p.ID()
			if (flagsMap[pid] & fl) == fl {
				continue
			}
			_, pPres, pErr2 := g.expandCommitTopology(ctx, p, true, false, false, true)
			if pErr2 != nil {
				return false, nil, pErr2
			}
			if !pPres {
				continue
			}
			if _, tPres, tErr := g.getCommitterTime(ctx, p, true, false); tErr != nil {
				return false, nil, tErr
			} else if !tPres {
				continue
			}
			putCommit(p, fl)
		}
	}

	onePaintedP2 = flagsMap[one.ID()]&paintParent2 != 0
	workPaintedP1 = make([]bool, len(work))
	for i, w := range work {
		workPaintedP1[i] = flagsMap[w.ID()]&paintParent1 != 0
	}
	return onePaintedP2, workPaintedP1, nil
}

func computeOrderedMergeBasesMany(
	ctx context.Context,
	g *graphTracker,
	one object.Commit,
	twos []object.Commit,
) ([]object.Commit, error) {
	list, err := paintDownToCommon(ctx, g, one, twos)
	if err != nil || len(list) <= 1 {
		return list, err
	}
	dedup, err := removeRedundantOrdered(ctx, g, list)
	if err != nil {
		return nil, err
	}
	sortCommitsByDateDesc(g, dedup)
	return dedup, nil
}

// MergeBases returns all best common ancestors of a and b ordered by descending
// committer time with priority-queue discovery tie-breaking.
func MergeBases(ctx context.Context, a, b object.Commit) (MergeBasesResult, error) {
	return MergeBasesMany(ctx, a, b)
}

// SingleMergeBase returns the first merge base of a and b in [MergeBases]
// order, together with whether multiple best bases existed, whether the shallow
// boundary was non-empty, and any promised cuts.
func SingleMergeBase(ctx context.Context, a, b object.Commit) (SingleMergeBaseResult, error) {
	res, err := MergeBases(ctx, a, b)
	if err != nil {
		return SingleMergeBaseResult{}, err
	}
	if len(res.Bases) == 0 {
		return SingleMergeBaseResult{
			Shallow:      res.Shallow,
			PromisedCuts: res.PromisedCuts,
		}, nil
	}
	return SingleMergeBaseResult{
		Base:         res.Bases[0],
		Multiple:     len(res.Bases) > 1,
		Shallow:      res.Shallow,
		PromisedCuts: res.PromisedCuts,
	}, nil
}

// MergeBasesMany returns all best elements of ancestors(one) ∩ (⋃_{t in twos}
// ancestors(t)) in deterministic descending committer-time order. When twos is
// empty, it returns [one] if visible or empty if one is an absent promised tip.
func MergeBasesMany(ctx context.Context, one object.Commit, twos ...object.Commit) (MergeBasesResult, error) {
	assertContext(ctx)
	all := make([]object.Commit, 0, 1+len(twos))
	all = append(all, one)
	all = append(all, twos...)
	if err := validateCommitsInput(all...); err != nil {
		return MergeBasesResult{}, err
	}
	ctx = shallow.WithQueryCache(ctx)
	g := newGraphTracker()
	if err := inspectAllReaders(ctx, g, all...); err != nil {
		return MergeBasesResult{}, err
	}
	bases, err := computeOrderedMergeBasesMany(ctx, g, one, twos)
	if err != nil {
		return MergeBasesResult{}, err
	}
	return MergeBasesResult{
		Bases:        bases,
		Shallow:      g.shallow,
		PromisedCuts: g.promisedCuts(),
	}, nil
}

// OctopusMergeBases returns all best common ancestors of every commit in tips,
// ordered deterministically by descending committer time.
func OctopusMergeBases(ctx context.Context, tips ...object.Commit) (MergeBasesResult, error) {
	assertContext(ctx)
	if err := validateCommitsInput(tips...); err != nil {
		return MergeBasesResult{}, err
	}
	ctx = shallow.WithQueryCache(ctx)
	g := newGraphTracker()
	if err := inspectAllReaders(ctx, g, tips...); err != nil {
		return MergeBasesResult{}, err
	}
	if len(tips) == 0 {
		return MergeBasesResult{Shallow: g.shallow}, nil
	}

	// Probe every tip so missing/corrupt tips fail even when an earlier step
	// narrows candidates to empty.
	visible := make([]bool, len(tips))
	for i, tip := range tips {
		_, pres, err := g.expandCommitTopology(ctx, tip, true, false, false, true)
		if err != nil {
			return MergeBasesResult{}, err
		}
		if pres {
			_, pres, err = g.getCommitterTime(ctx, tip, true, false)
			if err != nil {
				return MergeBasesResult{}, err
			}
		}
		visible[i] = pres
	}
	if len(tips) == 1 {
		var bases []object.Commit
		if visible[0] {
			bases = []object.Commit{tips[0]}
		}
		return MergeBasesResult{
			Bases:        bases,
			Shallow:      g.shallow,
			PromisedCuts: g.promisedCuts(),
		}, nil
	}
	for _, pres := range visible {
		if !pres {
			return MergeBasesResult{
				Shallow:      g.shallow,
				PromisedCuts: g.promisedCuts(),
			}, nil
		}
	}

	current := []object.Commit{tips[0]}
	for i := 1; i < len(tips); i++ {
		var next []object.Commit
		for _, cand := range current {
			bases, err := computeOrderedMergeBasesMany(ctx, g, tips[i], []object.Commit{cand})
			if err != nil {
				return MergeBasesResult{}, err
			}
			next = append(next, bases...)
		}
		current = next
		if len(current) == 0 {
			break
		}
	}

	// Deduplicate in first-occurrence order and remove redundant ancestors while
	// preserving survivor order.
	seen := make(map[object.ID]struct{}, len(current))
	dedup := make([]object.Commit, 0, len(current))
	for _, c := range current {
		if _, dup := seen[c.ID()]; dup {
			continue
		}
		seen[c.ID()] = struct{}{}
		dedup = append(dedup, c)
	}
	survivors, err := removeRedundantOrdered(ctx, g, dedup)
	if err != nil {
		return MergeBasesResult{}, err
	}
	return MergeBasesResult{
		Bases:        survivors,
		Shallow:      g.shallow,
		PromisedCuts: g.promisedCuts(),
	}, nil
}
