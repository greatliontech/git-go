package revision

import (
	"context"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
)

// SimplificationMode selects the history simplification policy when path or
// decoration selection is active. Dense vs. sparse retention of TREESAME
// commits is controlled orthogonally by [WalkOptions.Sparse].
type SimplificationMode uint8

const (
	// SimplifyDefault follows the first relevant TREESAME parent at merges.
	SimplifyDefault SimplificationMode = iota
	// SimplifyFullHistory follows all selected parents without TREESAME merge
	// diversion, retaining commits that differ from at least one relevant parent.
	SimplifyFullHistory
	// SimplifyMerges runs full-history traversal followed by bottom-up parent
	// and commit replacement (reducing redundant and TREESAME-root parents and
	// collapsing single-relevant-parent TREESAME commits).
	SimplifyMerges
	// SimplifyByDecoration runs full-history traversal with simplify-merges
	// treating commits in [WalkOptions.DecorationIDs] as non-TREESAME against
	// every parent.
	SimplifyByDecoration
)

// Valid reports whether m is a recognized [SimplificationMode].
func (m SimplificationMode) Valid() bool {
	return m <= SimplifyByDecoration
}

// String returns the human-readable name of m.
func (m SimplificationMode) String() string {
	switch m {
	case SimplifyDefault:
		return "default"
	case SimplifyFullHistory:
		return "full-history"
	case SimplifyMerges:
		return "simplify-merges"
	case SimplifyByDecoration:
		return "simplify-by-decoration"
	default:
		return fmt.Sprintf("SimplificationMode(%d)", uint8(m))
	}
}

// FollowMergeMode controls how single-path rename following ("--follow") emits
// and updates path state across merge commits.
type FollowMergeMode uint8

const (
	// FollowMergeOmit suppresses merge commits from output while still
	// propagating the followed path independently to each parent (default).
	FollowMergeOmit FollowMergeMode = iota
	// FollowMergeSeparate ("-m") compares each parent sequentially, showing the
	// merge if any parent differs and carrying path updates across parents.
	FollowMergeSeparate
	// FollowMergeFirstParent ("--diff-merges=1") compares only the first parent
	// for display and path update before propagating to all parents.
	FollowMergeFirstParent
	// FollowMergeCombined ("-c") includes merge commits in commit-only follow
	// output without mutating the current path before per-parent propagation.
	FollowMergeCombined
	// FollowMergeDenseCombined ("--cc") includes merge commits in commit-only
	// follow output without mutating the current path before per-parent propagation.
	FollowMergeDenseCombined
)

// Valid reports whether m is a recognized [FollowMergeMode].
func (m FollowMergeMode) Valid() bool {
	return m <= FollowMergeDenseCombined
}

// String returns the human-readable name of m.
func (m FollowMergeMode) String() string {
	switch m {
	case FollowMergeOmit:
		return "omit"
	case FollowMergeSeparate:
		return "separate"
	case FollowMergeFirstParent:
		return "first-parent"
	case FollowMergeCombined:
		return "combined"
	case FollowMergeDenseCombined:
		return "dense-combined"
	default:
		return fmt.Sprintf("FollowMergeMode(%d)", uint8(m))
	}
}

// FollowPathProvider is an optional capability implemented by [diff.Selector]
// values (such as compiled pathspecs) to report their single literal path and
// whether any pathspec magic disallowed by rename following is active.
type FollowPathProvider interface {
	FollowPathSpec() (path string, disallowedMagic bool)
}

// FollowOptions configures single-path rename-following commit walk selection
// ("--follow"). Plain scalar zero values for MinimumScore and RenameLimit mean
// literal 0% similarity ("-M0%") and unlimited rename matrix size respectively;
// use [DefaultFollowOptions] for Git's default thresholds.
type FollowOptions struct {
	Path         string
	MergeMode    FollowMergeMode
	ShowRootDiff bool
	MinimumScore int
	RenameLimit  int
	BreakOptions *diff.BreakOptions
}

// DefaultFollowOptions returns FollowOptions with Git's default root-diff
// emission enabled and default similarity (50% = 30000) and rename-limit (1000)
// thresholds.
func DefaultFollowOptions(path string) FollowOptions {
	return FollowOptions{
		Path:         path,
		MergeMode:    FollowMergeOmit,
		ShowRootDiff: true,
		MinimumScore: diff.DefaultSimilarityMinimum,
		RenameLimit:  diff.DefaultDiffRenameLimit,
	}
}

type treeDiffKind uint8

const (
	treeDiffSame treeDiffKind = iota
	treeDiffAddedOnly
	treeDiffRemovedOnly
	treeDiffChanged
)

type commitSimpState struct {
	parents           []object.Commit
	savedParents      []object.Commit
	hasSavedParents   bool
	treesame          bool
	pullMerge         bool
	perParentTreesame []bool
	simplified        object.Commit
	processed         bool
}

type simpEngine struct {
	tracker       *graphTracker
	selector      diff.Selector
	bloomPaths    []string
	hasBloomPaths bool

	prune           bool
	dense           bool
	retainTreeSame  bool
	simplifyHistory bool
	simplifyMerges  bool
	useDecoration   bool
	decorationSet   map[object.ID]struct{}
	firstParentOnly bool
	showPulls       bool
	removeEmpty     bool
	wantAncestry    bool
	fullDiff        bool

	isRelevant func(id object.ID) bool
	isExcluded func(id object.ID) bool

	states    map[object.ID]*commitSimpState
	stateSlab []commitSimpState
	treeCache map[object.ID]object.Tree
}

func newSimpEngine(
	tracker *graphTracker,
	opts WalkOptions,
	isRelevant func(id object.ID) bool,
	isExcluded func(id object.ID) bool,
) *simpEngine {
	hasPath := opts.PathSelector != nil
	if fn, ok := opts.PathSelector.(diff.SelectorFunc); ok && fn == nil {
		hasPath = false
	}
	useDec := opts.Simplification == SimplifyByDecoration
	prune := (hasPath || useDec) && opts.Follow == nil

	simplifyMerges := useDec || opts.Simplification == SimplifyMerges
	simplifyHistory := opts.Simplification != SimplifyFullHistory && !simplifyMerges
	dense := !opts.Sparse

	var decSet map[object.ID]struct{}
	if useDec {
		decSet = make(map[object.ID]struct{}, len(opts.DecorationIDs))
		for _, id := range opts.DecorationIDs {
			decSet[id] = struct{}{}
		}
	}

	var (
		bPaths []string
		bOK    bool
	)
	if hasPath {
		bPaths, bOK = extractBloomPaths(opts.PathSelector)
	}

	return &simpEngine{
		tracker:         tracker,
		selector:        opts.PathSelector,
		bloomPaths:      bPaths,
		hasBloomPaths:   bOK,
		prune:           prune,
		dense:           dense,
		retainTreeSame:  opts.RetainTreeSame,
		simplifyHistory: simplifyHistory,
		simplifyMerges:  simplifyMerges,
		useDecoration:   useDec,
		decorationSet:   decSet,
		firstParentOnly: opts.FirstParent,
		showPulls:       opts.ShowPulls,
		removeEmpty:     opts.RemoveEmpty,
		wantAncestry:    opts.RewriteParents,
		fullDiff:        opts.FullDiff,
		isRelevant:      isRelevant,
		isExcluded:      isExcluded,
		states:          make(map[object.ID]*commitSimpState),
		treeCache:       make(map[object.ID]object.Tree),
	}
}

func (se *simpEngine) stateFor(c object.Commit) *commitSimpState {
	id := c.ID()
	st, ok := se.states[id]
	if !ok {
		if len(se.stateSlab) == 0 {
			se.stateSlab = make([]commitSimpState, 64)
		}
		st = &se.stateSlab[0]
		se.stateSlab = se.stateSlab[1:]
		se.states[id] = st
	}
	return st
}

func (se *simpEngine) commitTree(ctx context.Context, c object.Commit) (object.Tree, error) {
	id := c.ID()
	if tr, ok := se.treeCache[id]; ok {
		return tr, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tr, err := c.Tree(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	if r := object.BoundReader(c); r != nil && object.BoundReader(tr) == nil {
		tr, _ = object.BindReader(tr, r).(object.Tree)
	}
	se.treeCache[id] = tr
	return tr, nil
}

func (se *simpEngine) checkBloomMaybeChanged(
	ctx context.Context,
	commit object.Commit,
	expectedRawFirstParent *object.ID,
	nthParent int,
) (mayHaveChanged bool, err error) {
	if nthParent != 0 || !se.hasBloomPaths {
		return true, nil
	}
	cid := commit.ID()
	raw := se.tracker.rawParents[cid]
	if expectedRawFirstParent == nil {
		if len(raw) != 0 {
			return true, nil
		}
	} else {
		if len(raw) == 0 || raw[0].ID() != *expectedRawFirstParent {
			return true, nil
		}
	}
	info, err := se.tracker.inspectCommitReader(ctx, commit)
	if err != nil {
		return false, object.AttachSourceErrorID(cid, err)
	}
	if !info.canUseBloomForCommit(cid) {
		return true, nil
	}
	for _, p := range se.bloomPaths {
		changed, err := info.accel.MayContainChangedPath(ctx, cid, p)
		if err != nil {
			return false, object.AttachSourceErrorID(cid, err)
		}
		if changed {
			return true, nil
		}
	}
	return false, nil
}

func (se *simpEngine) compareTrees(ctx context.Context, oldTree, newTree object.Tree) (treeDiffKind, error) {
	tOpts := diff.DefaultTreeWalkOptions()
	tOpts.Selector = se.selector

	var (
		sawAdd bool
		sawDel bool
		sawMod bool
	)
	for d, err := range diff.WalkTrees(ctx, oldTree, newTree, tOpts) {
		if err != nil {
			return treeDiffChanged, err
		}
		switch {
		case !d.Old.Present && d.New.Present:
			sawAdd = true
		case d.Old.Present && !d.New.Present:
			sawDel = true
		default:
			sawMod = true
		}
		if sawMod || (sawAdd && sawDel) {
			return treeDiffChanged, nil
		}
	}
	switch {
	case !sawAdd && !sawDel && !sawMod:
		return treeDiffSame, nil
	case sawAdd && !sawDel && !sawMod:
		return treeDiffAddedOnly, nil
	case sawDel && !sawAdd && !sawMod:
		return treeDiffRemovedOnly, nil
	default:
		return treeDiffChanged, nil
	}
}

func (se *simpEngine) isEmptySelectedTree(ctx context.Context, commit object.Commit, parentIndex int) (bool, error) {
	if se.selector == nil {
		tr, err := se.commitTree(ctx, commit)
		if err != nil {
			return false, err
		}
		entries, err := tr.Entries(ctx)
		if err != nil {
			return false, object.AttachSourceErrorID(commit.ID(), err)
		}
		return len(entries) == 0, nil
	}
	maybeChanged, err := se.checkBloomMaybeChanged(ctx, commit, nil, parentIndex)
	if err != nil {
		return false, err
	}
	if !maybeChanged {
		return true, nil
	}
	tr, err := se.commitTree(ctx, commit)
	if err != nil {
		return false, err
	}
	outcome, err := se.compareTrees(ctx, nil, tr)
	if err != nil {
		return false, err
	}
	return outcome == treeDiffSame, nil
}

func (se *simpEngine) compareParentTree(ctx context.Context, parent, commit object.Commit, parentIndex int) (treeDiffKind, error) {
	if se.useDecoration {
		if _, decorated := se.decorationSet[commit.ID()]; decorated {
			return treeDiffChanged, nil
		}
		if se.selector == nil {
			return treeDiffSame, nil
		}
	}
	parentID := parent.ID()
	maybeChanged, err := se.checkBloomMaybeChanged(ctx, commit, &parentID, parentIndex)
	if err != nil {
		return treeDiffChanged, err
	}
	if !maybeChanged {
		return treeDiffSame, nil
	}
	t1, err := se.commitTree(ctx, parent)
	if err != nil {
		return treeDiffChanged, err
	}
	t2, err := se.commitTree(ctx, commit)
	if err != nil {
		return treeDiffChanged, err
	}
	if t1.ID() == t2.ID() {
		return treeDiffSame, nil
	}
	return se.compareTrees(ctx, t1, t2)
}

func (se *simpEngine) ensureVisibleParentsLoaded(
	ctx context.Context,
	commit object.Commit,
	started, excluded bool,
) (*commitSimpState, bool, error) {
	st := se.stateFor(commit)
	if st.processed {
		return st, true, nil
	}
	raw, present, err := se.tracker.loadRawParents(ctx, commit, started, excluded)
	if err != nil || !present {
		return nil, present, err
	}
	visible := make([]object.Commit, 0, len(raw))
	edgeIDs := make([]object.ID, 0, len(raw))
	for i, p := range raw {
		if started && !excluded && se.firstParentOnly && i > 0 {
			continue
		}
		ok, err := se.tracker.probeCommitPresent(ctx, p, started, excluded)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			continue
		}
		if existing, have := se.tracker.commitsByID[p.ID()]; have {
			p = existing
		} else {
			se.tracker.commitsByID[p.ID()] = p
		}
		visible = append(visible, p)
		edgeIDs = append(edgeIDs, p.ID())
	}
	// Preserve remaining stored parents on st.parents for boundary and
	// parent-count inspection while positive first-parent traversal and
	// simplification stop after index 0.
	if started && !excluded && se.firstParentOnly && len(raw) > 1 {
		for i := 1; i < len(raw); i++ {
			p := raw[i]
			if se.tracker.isAbsentPromised(p.ID()) {
				continue
			}
			if existing, have := se.tracker.commitsByID[p.ID()]; have {
				p = existing
			}
			visible = append(visible, p)
		}
	}
	if err := se.tracker.recordReadVertexOwned(commit.ID(), edgeIDs, true); err != nil {
		return nil, false, err
	}
	st.parents = visible
	return st, true, nil
}

// simplifyCommitAtVisit evaluates visit-time path simplification and TREESAME
// parent selection on a non-excluded commit.
func (se *simpEngine) simplifyCommitAtVisit(
	ctx context.Context,
	commit object.Commit,
) (*commitSimpState, error) {
	st, present, err := se.ensureVisibleParentsLoaded(ctx, commit, true, false)
	if err != nil || !present {
		return st, err
	}
	if st.processed {
		return st, nil
	}
	st.processed = true

	if !se.prune || se.isExcluded(commit.ID()) {
		return st, nil
	}

	// Ensure commit's tree is readable when pruning is active.
	if _, err := se.commitTree(ctx, commit); err != nil {
		return nil, err
	}

	if len(st.parents) == 0 {
		same, err := se.isEmptySelectedTree(ctx, commit, 0)
		if err != nil {
			return nil, err
		}
		st.treesame = same
		return st, nil
	}

	// Sparse non-merge commits skip tree comparison and stay !TREESAME.
	if !se.dense && len(st.parents) == 1 {
		return st, nil
	}

	needPerParent := !se.simplifyHistory && !se.firstParentOnly && len(st.parents) > 1
	if needPerParent {
		st.perParentTreesame = make([]bool, len(st.parents))
	}

	relevantParents := 0
	relevantChange := false
	irrelevantChange := false

	for idx := 0; idx < len(st.parents); idx++ {
		if idx == 1 && se.firstParentOnly {
			break
		}
		p := st.parents[idx]
		// Ensure p is present in store before comparing trees.
		ok, err := se.tracker.probeCommitPresent(ctx, p, true, false)
		if err != nil {
			return nil, err
		}
		if !ok {
			// Cut absent promised parent discovered on 2nd+ slot.
			st.parents = slices.Delete(st.parents, idx, idx+1)
			if st.perParentTreesame != nil {
				st.perParentTreesame = slices.Delete(st.perParentTreesame, idx, idx+1)
			}
			idx--
			continue
		}

		rel := se.isRelevant(p.ID())
		if rel {
			relevantParents++
		}

		cmpOut, err := se.compareParentTree(ctx, p, commit, idx)
		if err != nil {
			return nil, err
		}
		switch cmpOut {
		case treeDiffSame:
			if !se.simplifyHistory || !rel {
				if st.perParentTreesame != nil {
					st.perParentTreesame[idx] = true
				}
				continue
			}
			if se.fullDiff && !st.hasSavedParents {
				st.savedParents = slices.Clone(st.parents)
				st.hasSavedParents = true
			}
			st.parents = []object.Commit{p}
			st.perParentTreesame = nil
			if err := se.tracker.updateReadEdges(commit.ID(), []object.ID{p.ID()}, true); err != nil {
				return nil, err
			}
			if !se.showPulls || idx == 0 {
				st.treesame = true
			}
			return st, nil

		case treeDiffAddedOnly:
			if se.removeEmpty {
				sameEmpty, err := se.isEmptySelectedTree(ctx, p, idx)
				if err != nil {
					return nil, err
				}
				if sameEmpty {
					pst, pPres, err := se.ensureVisibleParentsLoaded(ctx, p, true, false)
					if err != nil {
						return nil, err
					}
					if pPres {
						if se.fullDiff && !pst.hasSavedParents {
							pst.savedParents = slices.Clone(pst.parents)
							pst.hasSavedParents = true
						}
						pst.parents = nil
						pst.perParentTreesame = nil
						if err := se.tracker.updateReadEdges(p.ID(), nil, true); err != nil {
							return nil, err
						}
					}
				}
			}
			fallthrough
		case treeDiffRemovedOnly, treeDiffChanged:
			if rel {
				relevantChange = true
			} else {
				irrelevantChange = true
			}
			if idx == 0 {
				st.pullMerge = true
			}
		}
	}

	if relevantParents > 0 {
		st.treesame = !relevantChange
	} else {
		st.treesame = !irrelevantChange
	}
	return st, nil
}

func (se *simpEngine) dropParentTreeSame(ctx context.Context, commit object.Commit, st *commitSimpState, parentIdx int) error {
	if len(st.parents) == 0 {
		same, err := se.isEmptySelectedTree(ctx, commit, 0)
		if err != nil {
			return err
		}
		st.treesame = same
		st.perParentTreesame = nil
		return nil
	}
	if len(st.perParentTreesame) > parentIdx {
		st.perParentTreesame = slices.Delete(st.perParentTreesame, parentIdx, parentIdx+1)
	}
	if len(st.parents) == 1 {
		if len(st.perParentTreesame) == 1 && st.perParentTreesame[0] && se.dense {
			st.treesame = true
		} else {
			st.treesame = false
		}
		st.perParentTreesame = nil
	}
	return nil
}

func (se *simpEngine) recomputeTreeSame(st *commitSimpState) {
	if len(st.parents) <= 1 || len(st.perParentTreesame) != len(st.parents) {
		return
	}
	relevantParents := 0
	relevantChange := false
	irrelevantChange := false
	for i, p := range st.parents {
		same := st.perParentTreesame[i]
		if se.isRelevant(p.ID()) {
			relevantParents++
			if !same {
				relevantChange = true
			}
		} else if !same {
			irrelevantChange = true
		}
	}
	if relevantParents > 0 {
		st.treesame = !relevantChange
	} else {
		st.treesame = !irrelevantChange
	}
}

func (se *simpEngine) soleRelevantParent(parents []object.Commit) object.Commit {
	if len(parents) == 0 {
		return nil
	}
	if se.firstParentOnly || len(parents) == 1 {
		return parents[0]
	}
	var relevant object.Commit
	for _, p := range parents {
		if se.isRelevant(p.ID()) {
			if relevant != nil {
				return nil
			}
			relevant = p
		}
	}
	return relevant
}

func (se *simpEngine) dedupParents(ctx context.Context, commit object.Commit, st *commitSimpState) error {
	seen := make(map[object.ID]struct{}, len(st.parents))
	idx := 0
	for idx < len(st.parents) {
		pid := st.parents[idx].ID()
		if _, dup := seen[pid]; dup {
			st.parents = slices.Delete(st.parents, idx, idx+1)
			if st.perParentTreesame != nil {
				if err := se.dropParentTreeSame(ctx, commit, st, idx); err != nil {
					return err
				}
			}
			continue
		}
		seen[pid] = struct{}{}
		idx++
	}
	return nil
}

// runSimplifyMerges simplifies merge ancestry bottom-up over orderedCommits,
// returning the surviving commit slice in order.
func (se *simpEngine) runSimplifyMerges(ctx context.Context, orderedCommits []object.Commit) ([]object.Commit, error) {
	if !se.prune || len(orderedCommits) == 0 {
		return orderedCommits, nil
	}
	if se.fullDiff {
		for _, c := range orderedCommits {
			st := se.stateFor(c)
			if !st.hasSavedParents {
				st.savedParents = slices.Clone(st.parents)
				st.hasSavedParents = true
			}
		}
	}

	// Process parents before children by seeding the worklist in reverse order.
	worklist := make([]object.Commit, len(orderedCommits))
	for i, c := range orderedCommits {
		worklist[len(orderedCommits)-1-i] = c
	}

	for len(worklist) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var deferred []object.Commit
		for _, c := range worklist {
			st := se.stateFor(c)
			if st.simplified != nil {
				continue
			}
			if se.isExcluded(c.ID()) || len(st.parents) == 0 {
				st.simplified = c
				continue
			}

			limit := len(st.parents)
			if se.firstParentOnly && limit > 1 {
				limit = 1
			}
			ready := true
			for i := 0; i < limit; i++ {
				if se.stateFor(st.parents[i]).simplified == nil {
					deferred = append(deferred, st.parents[i])
					ready = false
				}
			}
			if !ready {
				deferred = append(deferred, c)
				continue
			}

			for i := 0; i < limit; i++ {
				st.parents[i] = se.stateFor(st.parents[i]).simplified
			}
			if se.firstParentOnly && len(st.parents) > 1 {
				st.parents = st.parents[:1]
				st.perParentTreesame = nil
			} else if err := se.dedupParents(ctx, c, st); err != nil {
				return nil, err
			}

			cnt := len(st.parents)
			if se.firstParentOnly && cnt > 1 {
				cnt = 1
			}
			if cnt > 1 {
				remove := make([]bool, len(st.parents))
				removeCount := 0

				// 1. Mark redundant parents (ancestors of another parent in the simplified graph).
				strictAnc := se.strictAncestorsInSimpGraph(st.parents)
				for i, p := range st.parents {
					if _, redundant := strictAnc[p.ID()]; redundant {
						remove[i] = true
						removeCount++
					}
				}

				// 2. Mark TREESAME root parents.
				for i, p := range st.parents {
					if remove[i] {
						continue
					}
					pst := se.stateFor(p)
					if len(pst.parents) == 0 && pst.treesame {
						remove[i] = true
						removeCount++
					}
				}

				// 3. Retain at least one TREESAME parent when all TREESAME parents were marked (-s ours topology preservation).
				if removeCount > 0 && len(st.perParentTreesame) == len(st.parents) {
					firstMarkedTS := -1
					hasKeptTS := false
					for i := range st.parents {
						if !st.perParentTreesame[i] {
							continue
						}
						if remove[i] {
							if firstMarkedTS < 0 {
								firstMarkedTS = i
							}
						} else {
							hasKeptTS = true
							break
						}
					}
					if !hasKeptTS && firstMarkedTS >= 0 {
						remove[firstMarkedTS] = false
						removeCount--
					}
				}

				// 4. Remove marked parents and update per-parent TREESAME tracking.
				if removeCount > 0 {
					for i := len(st.parents) - 1; i >= 0; i-- {
						if !remove[i] {
							continue
						}
						st.parents = slices.Delete(st.parents, i, i+1)
						if err := se.dropParentTreeSame(ctx, c, st, i); err != nil {
							return nil, err
						}
					}
					if !st.treesame {
						se.recomputeTreeSame(st)
					}
					cnt = len(st.parents)
				}
			}

			soleRel := se.soleRelevantParent(st.parents)
			if cnt == 0 ||
				se.isExcluded(c.ID()) ||
				!st.treesame ||
				soleRel == nil ||
				(se.showPulls && st.pullMerge) {
				st.simplified = c
			} else {
				st.simplified = se.stateFor(soleRel).simplified
			}
		}
		worklist = deferred
	}

	out := make([]object.Commit, 0, len(orderedCommits))
	for _, c := range orderedCommits {
		st := se.stateFor(c)
		if st.simplified != nil && st.simplified.ID() == c.ID() {
			out = append(out, c)
		}
	}
	return out, nil
}

func (se *simpEngine) simpNeighbors(c object.Commit) []object.Commit {
	if pst, ok := se.states[c.ID()]; ok && pst.processed {
		limit := pst.parents
		if se.firstParentOnly && len(limit) > 1 {
			limit = limit[:1]
		}
		return limit
	}
	edges := se.tracker.adj[c.ID()]
	if len(edges) == 0 {
		return nil
	}
	out := make([]object.Commit, 0, len(edges))
	for _, pid := range edges {
		if !se.tracker.isActiveNeighbor(c.ID(), pid) {
			continue
		}
		if pc, ok := se.tracker.commitsByID[pid]; ok {
			out = append(out, pc)
		}
	}
	return out
}

func (se *simpEngine) strictAncestorsInSimpGraph(parents []object.Commit) map[object.ID]struct{} {
	strictAnc := make(map[object.ID]struct{})
	var queue []object.Commit
	for _, p := range parents {
		for _, gp := range se.simpNeighbors(p) {
			if _, seen := strictAnc[gp.ID()]; !seen {
				strictAnc[gp.ID()] = struct{}{}
				queue = append(queue, gp)
			}
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range se.simpNeighbors(cur) {
			if _, seen := strictAnc[nxt.ID()]; !seen {
				strictAnc[nxt.ID()] = struct{}{}
				queue = append(queue, nxt)
			}
		}
	}
	return strictAnc
}

// shouldShowSimplified decides whether c is retained under dense vs. sparse history simplification.
func (se *simpEngine) shouldShowSimplified(c object.Commit) bool {
	if !se.prune || !se.dense || se.retainTreeSame {
		return true
	}
	st := se.stateFor(c)
	if !st.treesame {
		return true
	}
	if !se.wantAncestry {
		return false
	}
	if se.showPulls && st.pullMerge {
		return true
	}
	relCount := 0
	for _, p := range st.parents {
		if se.isRelevant(p.ID()) {
			relCount++
			if relCount >= 2 {
				return true
			}
		}
	}
	return false
}

// rewriteDisplayedParentsCollected rewrites c's displayed parents over an
// already-traversed graph.
func (se *simpEngine) rewriteDisplayedParentsCollected(ctx context.Context, c object.Commit) ([]object.Commit, error) {
	st := se.stateFor(c)
	if !se.prune {
		return slices.Clone(st.parents), nil
	}
	if !se.dense {
		if se.firstParentOnly && len(st.parents) > 1 {
			return slices.Clone(st.parents[:1]), nil
		}
		return slices.Clone(st.parents), nil
	}
	if se.fullDiff && !st.hasSavedParents {
		st.savedParents = slices.Clone(st.parents)
		st.hasSavedParents = true
	}

	limit := st.parents
	if se.firstParentOnly && len(limit) > 1 {
		limit = limit[:1]
	}

	rewritten := make([]object.Commit, 0, len(limit))
	seen := make(map[object.ID]struct{}, len(limit))
	for _, p := range limit {
		cur := p
		drop := false
		visitedStep := make(map[object.ID]struct{})
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if _, cyc := visitedStep[cur.ID()]; cyc {
				break
			}
			visitedStep[cur.ID()] = struct{}{}
			if se.isExcluded(cur.ID()) {
				break
			}
			pst := se.stateFor(cur)
			if !pst.treesame {
				break
			}
			if len(pst.parents) == 0 {
				drop = true
				break
			}
			next := se.soleRelevantParent(pst.parents)
			if next == nil {
				break
			}
			cur = next
		}
		if drop {
			continue
		}
		if _, dup := seen[cur.ID()]; dup {
			continue
		}
		seen[cur.ID()] = struct{}{}
		rewritten = append(rewritten, cur)
	}
	st.parents = rewritten
	return slices.Clone(rewritten), nil
}

// followTracker implements the single-path --follow rename-tracking state
// machine.
type followTracker struct {
	cfg            FollowOptions
	currentPath    string
	rememberedPath map[object.ID]string
	treeCache      map[object.ID]object.Tree
}

func newFollowTracker(cfg FollowOptions) *followTracker {
	return &followTracker{
		cfg:            cfg,
		currentPath:    cfg.Path,
		rememberedPath: make(map[object.ID]string),
		treeCache:      make(map[object.ID]object.Tree),
	}
}

func singleLiteralPathSelector(targetPath string) diff.Selector {
	return diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Path == targetPath {
			return diff.Selection{
				Select:      true,
				Descendants: diff.DescendantsInclude,
			}, nil
		}
		if in.Kind == diff.SubjectDirectory &&
			len(targetPath) > len(in.Path) &&
			targetPath[:len(in.Path)] == in.Path &&
			targetPath[len(in.Path)] == '/' {
			return diff.Selection{
				Select:      false,
				Descendants: diff.DescendantsInclude,
			}, nil
		}
		return diff.Selection{
			Select:      false,
			Descendants: diff.DescendantsExclude,
		}, nil
	})
}

func (ft *followTracker) commitTree(ctx context.Context, c object.Commit) (object.Tree, error) {
	id := c.ID()
	if tr, ok := ft.treeCache[id]; ok {
		return tr, nil
	}
	tr, err := c.Tree(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	if r := object.BoundReader(c); r != nil && object.BoundReader(tr) == nil {
		tr, _ = object.BindReader(tr, r).(object.Tree)
	}
	ft.treeCache[id] = tr
	return tr, nil
}

// diffTreeFollowSingle compares oldTree -> newTree at path using customOrDefault
// options; if the comparison yields a single addition at path, it runs full-tree
// rename/copy detection with FindCopiesHarder and SingleFollow to discover any
// source path.
func (ft *followTracker) diffTreeFollowSingle(
	ctx context.Context,
	oldTree, newTree object.Tree,
	path string,
	useCustomThresholds bool,
) (changed bool, nextPath string, err error) {
	nextPath = path
	tOpts := diff.DefaultTreeWalkOptions()
	tOpts.Selector = singleLiteralPathSelector(path)

	diffs, err := diff.Trees(ctx, oldTree, newTree, tOpts)
	if err != nil {
		return false, nextPath, err
	}
	if len(diffs) == 0 {
		return false, nextPath, nil
	}
	// Only a single addition (oldTree != nil, !Old.Present && New.Present)
	// triggers full-tree rename/copy source discovery.
	if oldTree == nil || len(diffs) != 1 || diffs[0].Old.Present || !diffs[0].New.Present {
		return true, nextPath, nil
	}

	fullDiffs, err := diff.Trees(ctx, oldTree, newTree, diff.DefaultTreeWalkOptions())
	if err != nil {
		return false, nextPath, err
	}
	if useCustomThresholds && ft.cfg.BreakOptions != nil {
		fullDiffs, err = diff.BreakRewrites(ctx, fullDiffs, *ft.cfg.BreakOptions)
		if err != nil {
			return false, nextPath, err
		}
	}

	copySources, err := diff.CollectCopySources(ctx, oldTree, diff.DefaultTreeWalkOptions())
	if err != nil {
		return false, nextPath, err
	}
	if copySources == nil {
		copySources = []diff.Side{}
	}

	gitOpts := diff.DefaultGitDetectionOptions()
	gitOpts.Mode = diff.DetectCopies
	gitOpts.FindCopiesHarder = true
	gitOpts.SingleFollow = path
	if useCustomThresholds {
		gitOpts.MinimumScore = ft.cfg.MinimumScore
		gitOpts.RenameLimit = ft.cfg.RenameLimit
	}

	detOpts := diff.DefaultDetectionOptions()
	detOpts.Policy = diff.GitDetectionPolicy(gitOpts)
	detOpts.Content = diff.EntryContentSource()
	detOpts.CopySources = copySources

	rep, err := diff.Detect(ctx, fullDiffs, detOpts)
	if err != nil {
		return false, nextPath, err
	}
	for _, d := range rep.Differences {
		if (d.Status == diff.StatusRenamed || d.Status == diff.StatusCopied) && d.New.Path == path {
			nextPath = d.Old.Path
			break
		}
	}
	return true, nextPath, nil
}

// stepCommit evaluates commit under --follow, returning whether commit is shown,
// the active path used at commit, and any source path discovered for its parent.
func (ft *followTracker) stepCommit(
	ctx context.Context,
	commit object.Commit,
	parents []object.Commit,
) (shown bool, pathAtCommit string, sourcePath string, err error) {
	if err := ctx.Err(); err != nil {
		return false, "", "", err
	}
	if stored, ok := ft.rememberedPath[commit.ID()]; ok && stored != "" {
		ft.currentPath = stored
	}
	pathAtCommit = ft.currentPath
	sourcePath = ft.currentPath

	isMerge := len(parents) > 1
	if len(parents) == 0 {
		if !ft.cfg.ShowRootDiff {
			return false, pathAtCommit, sourcePath, nil
		}
		cTree, err := ft.commitTree(ctx, commit)
		if err != nil {
			return false, "", "", err
		}
		changed, _, err := ft.diffTreeFollowSingle(ctx, nil, cTree, ft.currentPath, true)
		if err != nil {
			return false, "", "", err
		}
		return changed, pathAtCommit, sourcePath, nil
	}

	if !isMerge {
		pTree, err := ft.commitTree(ctx, parents[0])
		if err != nil {
			return false, "", "", err
		}
		cTree, err := ft.commitTree(ctx, commit)
		if err != nil {
			return false, "", "", err
		}
		changed, nextP, err := ft.diffTreeFollowSingle(ctx, pTree, cTree, ft.currentPath, true)
		if err != nil {
			return false, "", "", err
		}
		ft.currentPath = nextP
		sourcePath = nextP
		ft.rememberedPath[parents[0].ID()] = ft.currentPath
		return changed, pathAtCommit, sourcePath, nil
	}

	// Merge commit handling across FollowMergeMode policies.
	switch ft.cfg.MergeMode {
	case FollowMergeOmit:
		shown = false
	case FollowMergeSeparate:
		cTree, err := ft.commitTree(ctx, commit)
		if err != nil {
			return false, "", "", err
		}
		for _, p := range parents {
			pTree, err := ft.commitTree(ctx, p)
			if err != nil {
				return false, "", "", err
			}
			ch, nextP, err := ft.diffTreeFollowSingle(ctx, pTree, cTree, ft.currentPath, true)
			if err != nil {
				return false, "", "", err
			}
			if ch {
				shown = true
			}
			ft.currentPath = nextP
		}
		sourcePath = ft.currentPath
	case FollowMergeFirstParent:
		pTree, err := ft.commitTree(ctx, parents[0])
		if err != nil {
			return false, "", "", err
		}
		cTree, err := ft.commitTree(ctx, commit)
		if err != nil {
			return false, "", "", err
		}
		ch, nextP, err := ft.diffTreeFollowSingle(ctx, pTree, cTree, ft.currentPath, true)
		if err != nil {
			return false, "", "", err
		}
		shown = ch
		ft.currentPath = nextP
		sourcePath = nextP
	case FollowMergeCombined, FollowMergeDenseCombined:
		shown = true
	}

	// Propagate follow pathspec independently to each parent using fresh default
	// diff options.
	cTree, err := ft.commitTree(ctx, commit)
	if err != nil {
		return false, "", "", err
	}
	basePath := ft.currentPath
	for _, p := range parents {
		pTree, err := ft.commitTree(ctx, p)
		if err != nil {
			return false, "", "", err
		}
		_, propPath, err := ft.diffTreeFollowSingle(ctx, pTree, cTree, basePath, false)
		if err != nil {
			return false, "", "", err
		}
		ft.rememberedPath[p.ID()] = propPath
	}

	return shown, pathAtCommit, sourcePath, nil
}
