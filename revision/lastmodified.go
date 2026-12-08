package revision

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
)

// LastModifiedOptions configures [LastModified] using plain scalar and narrow
// capability fields whose zero values select default depth-0 leaf/directory
// attribution without intermediate tree entries on recursive descent.
type LastModifiedOptions struct {
	// Recursive enables unbounded subtree recursion. Mutually exclusive with a
	// non-zero MaxDepth.
	Recursive bool
	// MaxDepth bounds directory recursion to at most MaxDepth levels when
	// Recursive is false (0 selects top-level entries, matching the default).
	MaxDepth int
	// IncludeTrees retains intermediate directory entries alongside leaf
	// entries when recursing into subtrees.
	IncludeTrees bool
	// RelativePrefix restricts attribution to tree entries whose root-relative
	// paths begin with RelativePrefix.
	RelativePrefix string
	// Selector restricts candidate tree entries by path selector.
	Selector diff.Selector
	// MaxCount bounds the number of non-boundary commits popped before
	// attributing remaining paths as boundary entries when set.
	MaxCount opt.Val[int]
}

// DefaultLastModifiedOptions returns [LastModifiedOptions] with default
// settings (depth 0, IncludeTrees false, unbounded commit count).
func DefaultLastModifiedOptions() LastModifiedOptions {
	return LastModifiedOptions{}
}

// ValidateLastModifiedOptions checks option invariants ahead of commit/format
// and cancellation checks.
func ValidateLastModifiedOptions(opts LastModifiedOptions) error {
	if opts.MaxDepth < 0 {
		return &InvalidWalkOptionsError{
			Option: "MaxDepth",
			Reason: "negative MaxDepth; use Recursive for unbounded descent",
		}
	}
	if opts.Recursive && opts.MaxDepth != 0 {
		return &InvalidWalkOptionsError{
			Option: "Recursive",
			Reason: "Recursive cannot be combined with non-zero MaxDepth",
		}
	}
	if maxCount, ok := opts.MaxCount.Get(); ok && maxCount < 0 {
		return &InvalidWalkOptionsError{
			Option: "MaxCount",
			Reason: "negative maximum count",
		}
	}
	treeOpts := buildLastModifiedTreeOptions(opts)
	return diff.ValidateTreeWalkOptions(treeOpts)
}

func buildLastModifiedTreeOptions(opts LastModifiedOptions) diff.TreeWalkOptions {
	shape := diff.ShapeFilesOnly
	if opts.IncludeTrees {
		shape = diff.ShapeDirectories
	}
	var maxDepth opt.Val[int]
	if !opts.Recursive {
		maxDepth = opt.Of(opts.MaxDepth)
	}
	return diff.TreeWalkOptions{
		Shape:          shape,
		Selector:       opts.Selector,
		RelativePrefix: opts.RelativePrefix,
		MaxDepth:       maxDepth,
	}
}

// LastModifiedRequest specifies the positive starting commit, optional excluded
// commits, and [LastModifiedOptions] for [LastModified].
type LastModifiedRequest struct {
	Start    object.Commit
	Excludes []object.Commit
	Options  LastModifiedOptions
}

// LastModifiedEntry records the attributing commit ID (and whether attribution
// stopped at a walk boundary) for one path in the starting commit's tree.
type LastModifiedEntry struct {
	Path     string
	CommitID object.ID
	Boundary bool
}

// LastModifiedReport summarizes shallow-boundary and absent promised-commit
// cuts encountered during [LastModified].
type LastModifiedReport struct {
	Shallow      bool
	PromisedCuts []PromisedCut
}

// LastModified attributes each matching entry in req.Start's tree to the first
// commit in default traversal order at which no parent holds the identical
// entry, passing unattributed paths to the first parent in stored parent order
// whose tree holds the identical entry.
//
// Entries attributed to the same commit are emitted in canonical ascending path
// order.
func LastModified(ctx context.Context, req LastModifiedRequest) ([]LastModifiedEntry, LastModifiedReport, error) {
	assertContext(ctx)

	// 1. Validate options (including difftree MaxDepth/wildcard rules) ahead of
	// commit argument and cancellation checks.
	if err := ValidateLastModifiedOptions(req.Options); err != nil {
		return nil, LastModifiedReport{}, err
	}

	// 2. Validate Start and Excludes commit handles and format agreement ahead
	// of cancellation.
	var expectedFmt object.Format
	if err := validateCommitArg(req.Start, &expectedFmt); err != nil {
		return nil, LastModifiedReport{}, err
	}
	for _, ex := range req.Excludes {
		if err := validateCommitArg(ex, &expectedFmt); err != nil {
			return nil, LastModifiedReport{}, err
		}
	}
	ctx = shallow.WithQueryCache(ctx)

	// 3. Check cancellation before repository reads.
	if err := ctx.Err(); err != nil {
		return nil, LastModifiedReport{}, err
	}

	tracker := newGraphTracker()
	allInputCommits := make([]object.Commit, 0, 1+len(req.Excludes))
	allInputCommits = append(allInputCommits, req.Start)
	allInputCommits = append(allInputCommits, req.Excludes...)
	if err := inspectAllReaders(ctx, tracker, allInputCommits...); err != nil {
		return nil, LastModifiedReport{}, err
	}

	// Probe Start and Excludes presence/committer times upfront so corrupt or
	// missing commit tips fail truthfully even when Start is excluded or its
	// tree matches zero paths.
	_, startPresent, err := tracker.getCommitterTime(ctx, req.Start, true, false)
	if err != nil {
		return nil, LastModifiedReport{}, err
	}

	excludedTipIDs := make(map[object.ID]struct{}, len(req.Excludes))
	validExcludes := make([]object.Commit, 0, len(req.Excludes))
	for _, ex := range req.Excludes {
		if _, dup := excludedTipIDs[ex.ID()]; dup {
			continue
		}
		excludedTipIDs[ex.ID()] = struct{}{}
		_, pres, exErr := tracker.getCommitterTime(ctx, ex, false, true)
		if exErr != nil {
			return nil, LastModifiedReport{}, exErr
		}
		if pres {
			validExcludes = append(validExcludes, ex)
		}
	}

	if !startPresent {
		return nil, LastModifiedReport{
			Shallow:      tracker.shallow,
			PromisedCuts: tracker.promisedCuts(),
		}, nil
	}

	// When Start itself is directly listed in Excludes, the positive range is empty.
	if _, startDirectlyExcluded := excludedTipIDs[req.Start.ID()]; startDirectlyExcluded {
		return nil, LastModifiedReport{
			Shallow:      tracker.shallow,
			PromisedCuts: tracker.promisedCuts(),
		}, nil
	}

	// Enumerate matching target paths from Start's root tree.
	startTree, err := resolveLastModifiedTree(ctx, req.Start)
	if err != nil {
		return nil, LastModifiedReport{}, err
	}

	treeOpts := buildLastModifiedTreeOptions(req.Options)
	var allPaths []string
	for d, wErr := range diff.WalkTrees(ctx, nil, startTree, treeOpts) {
		if wErr != nil {
			return nil, LastModifiedReport{}, wErr
		}
		if d.New.Present {
			allPaths = append(allPaths, d.Path)
		}
	}
	if len(allPaths) == 0 {
		return nil, LastModifiedReport{
			Shallow:      tracker.shallow,
			PromisedCuts: tracker.promisedCuts(),
		}, nil
	}

	slices.Sort(allPaths)
	allPaths = slices.Compact(allPaths)
	pathIndex := make(map[string]int, len(allPaths))
	for i, p := range allPaths {
		pathIndex[p] = i
	}

	// Cache commit-graph topological generation numbers when sound across the
	// reader chain (no active replacements, shallow boundaries, or overrides).
	const genInfinity uint32 = math.MaxUint32
	genCache := make(map[object.ID]uint32)
	getGen := func(c object.Commit) (uint32, error) {
		cid := c.ID()
		if g, cached := genCache[cid]; cached {
			return g, nil
		}
		info, iErr := tracker.inspectCommitReader(ctx, c)
		if iErr != nil {
			return genInfinity, iErr
		}
		if info != nil && info.allowGeneration && info.accel != nil {
			topo, _, ok, gErr := info.accel.CommitGeneration(ctx, cid)
			if gErr != nil {
				return genInfinity, object.AttachSourceErrorID(cid, gErr)
			}
			if ok && topo > 0 {
				genCache[cid] = topo
				return topo, nil
			}
		}
		genCache[cid] = genInfinity
		return genInfinity, nil
	}

	if _, err := getGen(req.Start); err != nil {
		return nil, LastModifiedReport{}, err
	}
	for _, ex := range validExcludes {
		if _, err := getGen(ex); err != nil {
			return nil, LastModifiedReport{}, err
		}
	}

	cmpGenThenDate := func(a, b object.Commit) int {
		ga := genCache[a.ID()]
		gb := genCache[b.ID()]
		if ga != gb {
			return cmp.Compare(gb, ga)
		}
		return cmp.Compare(tracker.committerTime[b.ID()], tracker.committerTime[a.ID()])
	}

	sortCommitsByDateDesc(tracker, validExcludes)

	excluded := newLastModifiedExcludedFrontier(tracker, cmpGenThenDate, getGen, validExcludes)
	activeQueue := newCommitPrioQueue(cmpGenThenDate)

	queued := make(map[object.ID]bool)
	pendingByCommit := make(map[object.ID]*pathBitset)
	passedEdges := make(map[[2]object.ID]*pathBitset)
	exploredAdj := make(map[object.ID][]object.ID)

	startBits := newPathBitset(len(allPaths))
	startBits.setAll(len(allPaths))
	pendingByCommit[req.Start.ID()] = startBits
	queued[req.Start.ID()] = true
	activeQueue.Put(req.Start)

	changedMask := newPathBitset(len(allPaths))
	var results []LastModifiedEntry
	visitedCommits := 0

	appendAttributed := func(cid object.ID, bits *pathBitset, boundary bool) {
		for i := range allPaths {
			if bits.get(i) {
				results = append(results, LastModifiedEntry{
					Path:     allPaths[i],
					CommitID: cid,
					Boundary: boundary,
				})
			}
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, LastModifiedReport{}, err
		}
		c, ok := activeQueue.Get()
		if !ok {
			break
		}
		cid := c.ID()
		queued[cid] = false
		pending := pendingByCommit[cid]
		delete(pendingByCommit, cid)
		if pending == nil || pending.isEmpty() {
			continue
		}

		visitedCommits++
		if maxCount, ok := req.Options.MaxCount.Get(); ok && maxCount < visitedCommits {
			// Verify tree association exists on boundary commit.
			if _, err := resolveLastModifiedTree(ctx, c); err != nil {
				return nil, LastModifiedReport{}, err
			}
			appendAttributed(cid, pending, true)
			continue
		}

		cGen, err := getGen(c)
		if err != nil {
			return nil, LastModifiedReport{}, err
		}
		if err := excluded.advanceTo(ctx, cGen); err != nil {
			return nil, LastModifiedReport{}, err
		}
		if excluded.contains(cid) {
			// Verify tree association exists on boundary commit.
			if _, err := resolveLastModifiedTree(ctx, c); err != nil {
				return nil, LastModifiedReport{}, err
			}
			appendAttributed(cid, pending, true)
			continue
		}

		parents, cPres, err := tracker.loadRawParents(ctx, c, true, false)
		if err != nil {
			return nil, LastModifiedReport{}, err
		}
		if !cPres {
			continue
		}

		cTree, err := resolveLastModifiedTree(ctx, c)
		if err != nil {
			return nil, LastModifiedReport{}, err
		}
		cInfo, err := tracker.inspectCommitReader(ctx, c)
		if err != nil {
			return nil, LastModifiedReport{}, err
		}

		for parentIdx, parent := range parents {
			if err := ctx.Err(); err != nil {
				return nil, LastModifiedReport{}, err
			}
			pid := parent.ID()
			_, pPres, pErr := tracker.getCommitterTime(ctx, parent, true, false)
			if pErr != nil {
				return nil, LastModifiedReport{}, pErr
			}
			if !pPres {
				continue
			}
			if _, gErr := getGen(parent); gErr != nil {
				return nil, LastModifiedReport{}, gErr
			}

			needDiff := true
			if parentIdx == 0 && cInfo.canUseBloomForCommit(cid) && cGen != genInfinity {
				maybeChanged := false
				for i := range allPaths {
					if !pending.get(i) {
						continue
					}
					changed, bErr := cInfo.accel.MayContainChangedPath(ctx, cid, allPaths[i])
					if bErr != nil {
						return nil, LastModifiedReport{}, object.AttachSourceErrorID(cid, bErr)
					}
					if changed {
						maybeChanged = true
						break
					}
				}
				needDiff = maybeChanged
			}

			changedMask.clearAll()
			if needDiff {
				pTree, tErr := resolveLastModifiedTree(ctx, parent)
				if tErr != nil {
					return nil, LastModifiedReport{}, tErr
				}
				for d, dErr := range diff.WalkTrees(ctx, pTree, cTree, treeOpts) {
					if dErr != nil {
						return nil, LastModifiedReport{}, dErr
					}
					if idx, ok := pathIndex[d.Path]; ok && pending.get(idx) {
						changedMask.set(idx)
					}
				}
			}

			edgeKey := [2]object.ID{cid, pid}
			edgeSeen := passedEdges[edgeKey]
			if edgeSeen == nil {
				edgeSeen = newPathBitset(len(allPaths))
				passedEdges[edgeKey] = edgeSeen
			}
			exploredAdj[cid] = appendUniqueID(exploredAdj[cid], pid)

			parentPending := pendingByCommit[pid]
			passedAny := false
			for i := range allPaths {
				if !pending.get(i) || changedMask.get(i) {
					continue
				}
				if edgeSeen.get(i) {
					if cyc := findGraphCycle(cid, pid, exploredAdj); len(cyc) > 0 {
						return nil, LastModifiedReport{}, &GraphCycleError{Cycle: cyc}
					}
				}
				if parentPending == nil {
					parentPending = newPathBitset(len(allPaths))
				}
				edgeSeen.set(i)
				pending.unset(i)
				parentPending.set(i)
				passedAny = true
			}

			if passedAny {
				pendingByCommit[pid] = parentPending
				if !queued[pid] {
					queued[pid] = true
					activeQueue.Put(parent)
				}
			}

			if pending.isEmpty() {
				break
			}
		}

		// Paths still pending on c differed from every parent; attribute them
		// to c in canonical ascending path order.
		if !pending.isEmpty() {
			appendAttributed(cid, pending, false)
		}
	}

	// Ensure canonical path ordering within any adjacent runs sharing the same
	// commit.
	canonicalizeSameCommitRuns(results)

	return results, LastModifiedReport{
		Shallow:      tracker.shallow,
		PromisedCuts: tracker.promisedCuts(),
	}, nil
}

type lastModifiedExcludedFrontier struct {
	tracker *graphTracker
	getGen  func(object.Commit) (uint32, error)
	pq      *commitPrioQueue
	seen    map[object.ID]bool
}

func newLastModifiedExcludedFrontier(
	tracker *graphTracker,
	cmpFn func(a, b object.Commit) int,
	getGen func(object.Commit) (uint32, error),
	seeds []object.Commit,
) *lastModifiedExcludedFrontier {
	f := &lastModifiedExcludedFrontier{
		tracker: tracker,
		getGen:  getGen,
		pq:      newCommitPrioQueue(cmpFn),
		seen:    make(map[object.ID]bool, len(seeds)),
	}
	for _, ex := range seeds {
		f.seen[ex.ID()] = true
		f.pq.Put(ex)
	}
	return f
}

func (f *lastModifiedExcludedFrontier) contains(id object.ID) bool {
	return f.seen[id]
}

// advanceTo expands excluded commits whose generation is at least minGen so
// any excluded ancestor reaching minGen is recorded in f.seen.
func (f *lastModifiedExcludedFrontier) advanceTo(ctx context.Context, minGen uint32) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, ok := f.pq.Get()
		if !ok {
			return nil
		}
		parents, pres, err := f.tracker.loadRawParents(ctx, n, false, true)
		if err != nil {
			return err
		}
		if pres {
			for _, p := range parents {
				pid := p.ID()
				if f.seen[pid] {
					continue
				}
				_, pPres, pErr := f.tracker.getCommitterTime(ctx, p, false, true)
				if pErr != nil {
					return pErr
				}
				if !pPres {
					continue
				}
				if _, gErr := f.getGen(p); gErr != nil {
					return gErr
				}
				f.seen[pid] = true
				f.pq.Put(p)
			}
		}
		nGen, gErr := f.getGen(n)
		if gErr != nil {
			return gErr
		}
		if nGen < minGen {
			return nil
		}
	}
}

func resolveLastModifiedTree(ctx context.Context, c object.Commit) (object.Tree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tr, err := c.Tree(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(c.ID(), err)
	}
	if tr == nil || !tr.ID().IsSet() || tr.ID().IsNull() {
		return nil, &object.CapabilityUnavailableError{
			Capability:         "Commit.Tree",
			Subject:            c.ID().String(),
			RequestedSemantics: "last-modified attribution requires commit root tree association",
		}
	}
	return tr, nil
}

func canonicalizeSameCommitRuns(entries []LastModifiedEntry) {
	for i := 0; i < len(entries); {
		j := i + 1
		for j < len(entries) && entries[j].CommitID == entries[i].CommitID && entries[j].Boundary == entries[i].Boundary {
			j++
		}
		if j-i > 1 {
			slices.SortFunc(entries[i:j], func(a, b LastModifiedEntry) int {
				return strings.Compare(a.Path, b.Path)
			})
		}
		i = j
	}
}

func appendUniqueID(ids []object.ID, id object.ID) []object.ID {
	if slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

func findGraphCycle(from, to object.ID, adj map[object.ID][]object.ID) []object.ID {
	if from == to {
		return []object.ID{from, from}
	}
	parent := make(map[object.ID]object.ID)
	visited := map[object.ID]bool{to: true}
	bfs := []object.ID{to}
	for len(bfs) > 0 {
		cur := bfs[0]
		bfs = bfs[1:]
		for _, nxt := range adj[cur] {
			if nxt == from {
				var loop []object.ID
				for u := cur; ; {
					loop = append(loop, u)
					if u == to {
						break
					}
					u = parent[u]
				}
				slices.Reverse(loop)
				loop = append([]object.ID{from}, loop...)
				return canonicalSimpleCycle(loop)
			}
			if !visited[nxt] {
				visited[nxt] = true
				parent[nxt] = cur
				bfs = append(bfs, nxt)
			}
		}
	}
	return []object.ID{from, to, from}
}

type pathBitset struct {
	words []uint64
}

func newPathBitset(n int) *pathBitset {
	return &pathBitset{
		words: make([]uint64, (n+63)/64),
	}
}

func (b *pathBitset) get(i int) bool {
	return b.words[i/64]&(uint64(1)<<(uint(i)%64)) != 0
}

func (b *pathBitset) set(i int) {
	b.words[i/64] |= uint64(1) << (uint(i) % 64)
}

func (b *pathBitset) unset(i int) {
	b.words[i/64] &^= uint64(1) << (uint(i) % 64)
}

func (b *pathBitset) setAll(n int) {
	if n <= 0 {
		return
	}
	full := n / 64
	for i := range full {
		b.words[i] = ^uint64(0)
	}
	if rem := uint(n % 64); rem > 0 {
		b.words[full] = (uint64(1) << rem) - 1
	}
}

func (b *pathBitset) clearAll() {
	clear(b.words)
}

func (b *pathBitset) isEmpty() bool {
	for _, w := range b.words {
		if w != 0 {
			return false
		}
	}
	return true
}
