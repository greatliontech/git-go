package describe

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
)

// StatusProbe is a narrow read-only capability seam reporting whether tracked
// index or worktree state has uncommitted modifications relative to the
// described commit. Implementations must leave index entries and fingerprints
// unchanged.
type StatusProbe interface {
	CheckWorktreeDirty(ctx context.Context) (dirty bool, err error)
}

// StatusProbeFunc adapts an ordinary function to [StatusProbe].
type StatusProbeFunc func(ctx context.Context) (dirty bool, err error)

// CheckWorktreeDirty calls f(ctx).
func (f StatusProbeFunc) CheckWorktreeDirty(ctx context.Context) (bool, error) {
	assertContext(ctx)
	if f == nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, &InvalidOptionsError{
			Option: "StatusProbe",
			Reason: "nil StatusProbeFunc",
		}
	}
	return f(ctx)
}

// Options configures commit and blob description using plain scalar and narrow
// capability fields whose zero values select literal false/0/nil behavior:
// MaxCandidates == 0 selects exact-match-only mode, SuppressSuffix == true
// suppresses ordinary non-mismatched suffixes (rendering full-width hex when an
// ID is required), and StatusProbe != nil enables worktree dirty probing. Call
// [DefaultOptions] for standard multi-candidate and automatic-abbreviation
// defaults.
type Options struct {
	Scope                    NameScope
	Include                  []pattern.Matcher
	Exclude                  []pattern.Matcher
	AllowCustomRefNamespaces bool
	MaxCandidates            int
	FirstParent              bool
	Long                     bool
	Fallback                 bool
	SuppressSuffix           bool
	Abbreviator              object.IDAbbreviator
	StatusProbe              StatusProbe
	DirtySuffix              string
	CheckBroken              bool
	BrokenSuffix             string
}

// DefaultOptions returns [Options] initialized with standard defaults:
// annotated-tag scope, candidate limit 10, automatic unique abbreviation, and
// default "-dirty" / "-broken" suffixes (leaving StatusProbe nil and
// CheckBroken false until explicitly enabled).
func DefaultOptions() Options {
	return Options{
		Scope:         ScopeAnnotatedTags,
		MaxCandidates: DefaultMaxCandidates,
		DirtySuffix:   DefaultDirtySuffix,
		BrokenSuffix:  DefaultBrokenSuffix,
	}
}

func validateMatchers(optionName string, matchers []pattern.Matcher) error {
	for i, m := range matchers {
		if m == nil {
			return &InvalidOptionsError{
				Option: optionName,
				Value:  strconv.Itoa(i),
				Reason: fmt.Sprintf("nil pattern.Matcher at index %d", i),
			}
		}
		if fn, ok := m.(pattern.Func); ok && fn == nil {
			return &InvalidOptionsError{
				Option: optionName,
				Value:  strconv.Itoa(i),
				Reason: fmt.Sprintf("nil pattern.Func at index %d", i),
			}
		}
	}
	return nil
}

// ValidateOptions checks standalone option invariants on opts ahead of
// object/commit checks, context cancellation, and repository reads.
func ValidateOptions(opts Options) error {
	if !opts.Scope.Valid() {
		return &InvalidOptionsError{
			Option: "Scope",
			Value:  opts.Scope.String(),
			Reason: fmt.Sprintf("unknown NameScope %d", uint8(opts.Scope)),
		}
	}
	if opts.MaxCandidates < 0 {
		return &InvalidOptionsError{
			Option: "MaxCandidates",
			Value:  strconv.Itoa(opts.MaxCandidates),
			Reason: "candidate limit must be non-negative",
		}
	}
	if opts.Long && opts.SuppressSuffix {
		return &InvalidOptionsError{
			Option: "Long",
			Reason: "Long cannot be combined with SuppressSuffix",
		}
	}
	if fn, ok := opts.Abbreviator.(object.IDAbbreviatorFunc); ok && fn == nil {
		return &InvalidOptionsError{
			Option: "Abbreviator",
			Reason: "nil IDAbbreviatorFunc",
		}
	}
	if fn, ok := opts.StatusProbe.(StatusProbeFunc); ok && fn == nil {
		return &InvalidOptionsError{
			Option: "StatusProbe",
			Reason: "nil StatusProbeFunc",
		}
	}
	if opts.CheckBroken && opts.StatusProbe == nil {
		return &InvalidOptionsError{
			Option: "StatusProbe",
			Reason: "CheckBroken requires a non-nil StatusProbe",
		}
	}
	if err := validateMatchers("Include", opts.Include); err != nil {
		return err
	}
	return validateMatchers("Exclude", opts.Exclude)
}

// CandidateMatch describes one candidate reference matched during commit
// description, including its reference spelling, rendered display name,
// annotated-tag metadata, depth, and 1-based discovery order.
type CandidateMatch struct {
	RefName           reference.Name
	DisplayName       string
	EmbeddedTagName   string
	TagID             object.ID
	ImmediateTargetID object.ID
	CommitID          object.ID
	Priority          CandidatePriority
	TagNameMismatch   bool
	Depth             int
	DiscoveryOrder    int
}

// Result holds both the canonical rendered identifier and structured candidate,
// search-accounting, worktree-status, and shallow/promisor diagnostics for a
// described commit.
type Result struct {
	Identifier     string
	CommitID       object.ID
	AbbreviatedID  string
	Match          *CandidateMatch
	Distance       int
	FallbackUsed   bool
	Candidates     []CandidateMatch
	VisitedCommits int
	StoppedAt      object.ID
	Dirty          bool
	Broken         bool
	StatusErr      error
	Shallow        bool
	PromisedCuts   []revision.PromisedCut
}

func validateReaderAndScanner(objs object.Reader, refs reference.Scanner) (object.Format, error) {
	if objs == nil {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Objects",
			Reason: "nil object.Reader",
			Cause:  &object.InvalidLookupArgumentError{},
		}
	}
	if refs == nil {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "References",
			Reason: "nil reference.Scanner",
		}
	}
	var expectedFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format() != object.FormatUnset {
		expectedFmt = f.Format()
		if !expectedFmt.Valid() {
			return object.FormatUnset, &InvalidOptionsError{
				Option: "Objects",
				Value:  expectedFmt.String(),
				Reason: "invalid object store hash format",
				Cause:  &object.InvalidIDError{Format: expectedFmt},
			}
		}
	}
	if rf, ok := reference.UnwrapAs[reference.Formatter](refs); ok && rf.Format() != object.FormatUnset {
		rFmt := rf.Format()
		if !rFmt.Valid() {
			return object.FormatUnset, &InvalidOptionsError{
				Option: "References",
				Value:  rFmt.String(),
				Reason: "invalid reference store hash format",
				Cause:  &object.InvalidIDError{Format: rFmt},
			}
		}
		if !expectedFmt.Valid() {
			expectedFmt = rFmt
		} else if rFmt != expectedFmt {
			return object.FormatUnset, &InvalidOptionsError{
				Option: "References",
				Reason: "reference store format does not match object store format",
				Cause:  &object.FormatMismatchError{Expected: expectedFmt, Actual: rFmt},
			}
		}
	}
	return expectedFmt, nil
}

func validateCommitOperand(optionName string, c object.Commit, expectedFmt *object.Format) error {
	if c == nil {
		return &InvalidOptionsError{
			Option: optionName,
			Reason: "nil object.Commit",
			Cause:  &object.InvalidLookupArgumentError{},
		}
	}
	cFmt := c.Format()
	id := c.ID()
	if !cFmt.Valid() {
		return &InvalidOptionsError{
			Option: optionName,
			Value:  cFmt.String(),
			Reason: "invalid commit hash format",
			Cause:  &object.InvalidIDError{Format: cFmt},
		}
	}
	if id.IsSet() && id.Format() != cFmt {
		return &InvalidOptionsError{
			Option: optionName,
			Value:  id.String(),
			Reason: "commit ID format does not match commit format",
			Cause:  &object.FormatMismatchError{Expected: cFmt, Actual: id.Format(), ID: id},
		}
	}
	if expectedFmt != nil {
		if !expectedFmt.Valid() {
			*expectedFmt = cFmt
		} else if cFmt != *expectedFmt {
			return &InvalidOptionsError{
				Option: optionName,
				Value:  id.String(),
				Reason: "commit format does not match store format",
				Cause:  &object.FormatMismatchError{Expected: *expectedFmt, Actual: cFmt, ID: id},
			}
		}
	}
	if !id.IsSet() || id.IsNull() {
		return &InvalidOptionsError{
			Option: optionName,
			Value:  id.String(),
			Reason: "unset or null commit ID",
			Cause:  &object.InvalidLookupArgumentError{ID: id},
		}
	}
	if k := c.Kind(); k != object.KindCommit {
		return &InvalidOptionsError{
			Option: optionName,
			Value:  k.String(),
			Reason: "supplied object is not a commit",
			Cause:  &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindCommit, Actual: k},
		}
	}
	return nil
}

func bindAndVerifyCommit(ctx context.Context, objs object.Reader, commit object.Commit, gt *revision.GraphTracker) (object.Commit, error) {
	cid := commit.ID()
	obj, err := objs.Object(ctx, cid)
	if err == nil {
		if obj.Kind() != object.KindCommit {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       cid,
				Expected: object.KindCommit,
				Actual:   obj.Kind(),
			}
		}
		bound, ok := obj.(object.Commit)
		if !ok {
			upgraded, uErr := object.NewLazyObject(cid, object.KindCommit, obj, objs)
			if uErr != nil {
				return nil, uErr
			}
			bound = upgraded.(object.Commit)
		}
		if err := gt.InspectCommits(ctx, bound); err != nil {
			return nil, err
		}
		if !object.HasInMemoryPayload(bound) {
			if _, pErr := bound.Parents(ctx); pErr != nil {
				return nil, object.AttachSourceErrorID(cid, pErr)
			}
		}
		return bound, nil
	}
	if !errors.Is(err, promisor.ErrPromised) && errors.Is(err, object.ErrNotFound) && object.HasInMemoryPayload(commit) {
		bound, ok := object.BindReader(commit, objs).(object.Commit)
		if !ok {
			bound = commit
		}
		probeHandle, lErr := revision.LazyCommit(cid, objs)
		if lErr == nil {
			if iErr := gt.InspectCommits(ctx, probeHandle); iErr != nil {
				return nil, iErr
			}
		}
		if iErr := gt.InspectCommits(ctx, bound); iErr != nil {
			return nil, iErr
		}
		return bound, nil
	}
	return nil, object.AttachSourceErrorID(cid, err)
}

func abbreviateTargetID(
	ctx context.Context,
	objs object.Reader,
	id object.ID,
	opts Options,
	format object.Format,
) (string, error) {
	hex := id.String()
	if opts.SuppressSuffix {
		return hex, nil
	}
	if opts.Abbreviator != nil {
		out, err := opts.Abbreviator.AbbreviateID(ctx, id)
		if err != nil {
			var abbrOptErr *object.InvalidAbbrevOptionsError
			if errors.As(err, &abbrOptErr) {
				return "", &InvalidOptionsError{
					Option: "Abbreviator",
					Value:  abbrOptErr.Value,
					Reason: abbrOptErr.Error(),
					Cause:  err,
				}
			}
			return "", err
		}
		if len(out) < object.MinAbbrevLen || len(out) > len(hex) || !strings.HasPrefix(hex, out) {
			return "", &InvalidOptionsError{
				Option: "Abbreviator",
				Value:  out,
				Reason: fmt.Sprintf("abbreviated ID %q is not a valid %d..%d hex prefix of %s", out, object.MinAbbrevLen, len(hex), hex),
			}
		}
		return out, nil
	}
	resolver, _ := object.UnwrapAs[object.PrefixResolver](objs)
	return object.UniqueIDAbbreviator(resolver, -1, 0, format).AbbreviateID(ctx, id)
}

func applyWorktreeStatus(ctx context.Context, opts Options, res *Result) error {
	if opts.StatusProbe == nil {
		return nil
	}
	dirty, sErr := opts.StatusProbe.CheckWorktreeDirty(ctx)
	if sErr != nil {
		if ctx.Err() != nil && (errors.Is(sErr, context.Canceled) || errors.Is(sErr, context.DeadlineExceeded)) {
			return sErr
		}
		if opts.CheckBroken {
			res.Broken = true
			res.StatusErr = sErr
			res.Identifier += opts.BrokenSuffix
			return nil
		}
		return sErr
	}
	if dirty {
		res.Dirty = true
		res.Identifier += opts.DirtySuffix
	}
	return nil
}

type describeQueueEntry struct {
	commit        object.Commit
	committerTime int64
	seq           uint64
}

type describePrioQueue struct {
	seq   uint64
	items []describeQueueEntry
}

func (pq *describePrioQueue) Len() int { return len(pq.items) }

func (pq *describePrioQueue) less(i, j int) bool {
	a, b := pq.items[i], pq.items[j]
	if a.committerTime != b.committerTime {
		return a.committerTime > b.committerTime
	}
	return a.seq < b.seq
}

func (pq *describePrioQueue) Push(c object.Commit, committerTime int64) {
	entry := describeQueueEntry{
		commit:        c,
		committerTime: committerTime,
		seq:           pq.seq,
	}
	pq.seq++
	pq.items = append(pq.items, entry)
	for ix := len(pq.items) - 1; ix > 0; {
		parent := (ix - 1) / 2
		if !pq.less(ix, parent) {
			break
		}
		pq.items[parent], pq.items[ix] = pq.items[ix], pq.items[parent]
		ix = parent
	}
}

func (pq *describePrioQueue) Pop() (describeQueueEntry, bool) {
	n := len(pq.items)
	if n == 0 {
		return describeQueueEntry{}, false
	}
	top := pq.items[0]
	last := pq.items[n-1]
	pq.items[n-1] = describeQueueEntry{}
	pq.items = pq.items[:n-1]
	if len(pq.items) == 0 {
		return top, true
	}
	pq.items[0] = last
	for ix := 0; ix*2+1 < len(pq.items); {
		child := ix*2 + 1
		if child+1 < len(pq.items) && pq.less(child+1, child) {
			child++
		}
		if !pq.less(child, ix) {
			break
		}
		pq.items[ix], pq.items[child] = pq.items[child], pq.items[ix]
		ix = child
	}
	return top, true
}

type candidateBitSet struct {
	low uint64
	hi  []uint64
}

func (b *candidateBitSet) set(bit int) {
	if bit < 64 {
		b.low |= uint64(1) << uint(bit)
		return
	}
	wIdx := (bit - 64) / 64
	if wIdx >= len(b.hi) {
		grown := make([]uint64, wIdx+1)
		copy(grown, b.hi)
		b.hi = grown
	}
	b.hi[wIdx] |= uint64(1) << uint((bit-64)%64)
}

func (b *candidateBitSet) has(bit int) bool {
	if bit < 64 {
		return (b.low & (uint64(1) << uint(bit))) != 0
	}
	wIdx := (bit - 64) / 64
	if wIdx >= len(b.hi) {
		return false
	}
	return (b.hi[wIdx] & (uint64(1) << uint((bit-64)%64))) != 0
}

func (b *candidateBitSet) hasAll(n int) bool {
	if n <= 0 {
		return true
	}
	if n < 64 {
		mask := (uint64(1) << uint(n)) - 1
		return (b.low & mask) == mask
	}
	if b.low != ^uint64(0) {
		return false
	}
	rem := n - 64
	fullWords := rem / 64
	tailBits := rem % 64
	needWords := fullWords
	if tailBits > 0 {
		needWords++
	}
	if len(b.hi) < needWords {
		return false
	}
	for i := range fullWords {
		if b.hi[i] != ^uint64(0) {
			return false
		}
	}
	if tailBits > 0 {
		mask := (uint64(1) << uint(tailBits)) - 1
		return (b.hi[fullWords] & mask) == mask
	}
	return true
}

func (b *candidateBitSet) clone() candidateBitSet {
	return candidateBitSet{
		low: b.low,
		hi:  slices.Clone(b.hi),
	}
}

func (b *candidateBitSet) orWithDelta(src candidateBitSet) (candidateBitSet, bool) {
	var delta candidateBitSet
	changed := false
	if dLow := src.low &^ b.low; dLow != 0 {
		b.low |= dLow
		delta.low = dLow
		changed = true
	}
	for i, w := range src.hi {
		var cur uint64
		if i < len(b.hi) {
			cur = b.hi[i]
		}
		d := w &^ cur
		if d == 0 {
			continue
		}
		if len(b.hi) < len(src.hi) {
			grown := make([]uint64, len(src.hi))
			copy(grown, b.hi)
			b.hi = grown
		}
		if len(delta.hi) == 0 {
			delta.hi = make([]uint64, len(src.hi))
		}
		b.hi[i] |= d
		delta.hi[i] = d
		changed = true
	}
	return delta, changed
}

type activeCandidate struct {
	cand           *knownCandidate
	depth          int
	discoveryOrder int
}

type describeNode struct {
	commit      object.Commit
	parents     []object.ID
	children    []object.ID
	expanded    bool
	within      candidateBitSet
	failedEpoch int
}

func propagateWithin(
	nodes map[object.ID]*describeNode,
	start *describeNode,
	initialDelta candidateBitSet,
	trackK int,
	markedEpoch *int,
) {
	type propItem struct {
		node  *describeNode
		delta candidateBitSet
	}
	stack := []propItem{{node: start, delta: initialDelta}}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, pid := range top.node.parents {
			pNode := nodes[pid]
			if pNode == nil {
				continue
			}
			wasAll := trackK > 0 && pNode.within.hasAll(trackK)
			nextDelta, changed := pNode.within.orWithDelta(top.delta)
			if !changed {
				continue
			}
			if trackK > 0 && !wasAll && pNode.within.hasAll(trackK) {
				*markedEpoch++
			}
			if pNode.expanded {
				stack = append(stack, propItem{node: pNode, delta: nextDelta})
			}
		}
	}
}

func allUnmarkedReach(nodes map[object.ID]*describeNode, targetID object.ID, numCandidates int) bool {
	reached := map[object.ID]struct{}{targetID: {}}
	stack := []object.ID{targetID}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, ch := range nodes[cur].children {
			if _, seen := reached[ch]; !seen {
				reached[ch] = struct{}{}
				stack = append(stack, ch)
			}
		}
	}
	for id, n := range nodes {
		if n.within.hasAll(numCandidates) {
			continue
		}
		if _, ok := reached[id]; !ok {
			return false
		}
	}
	return true
}

func discardAbsentNode(nodes map[object.ID]*describeNode, cid object.ID) {
	node := nodes[cid]
	if node == nil {
		return
	}
	delete(nodes, cid)
	for _, childID := range node.children {
		if ch := nodes[childID]; ch != nil {
			ch.parents = slices.DeleteFunc(ch.parents, func(pid object.ID) bool {
				return pid == cid
			})
		}
	}
}

func expandDescribeNodePhase1(
	ctx context.Context,
	gt *revision.GraphTracker,
	nodes map[object.ID]*describeNode,
	pq *describePrioQueue,
	node *describeNode,
	firstParent bool,
	hasActivePromisor bool,
	sawMerge *bool,
) (bool, error) {
	parents, present, err := gt.ExpandParents(ctx, node.commit, revision.ExpandParentsOptions{
		Started:         true,
		FirstParentOnly: firstParent,
		CheckCycles:     true,
	})
	if err != nil {
		return false, err
	}
	if !present {
		discardAbsentNode(nodes, node.commit.ID())
		return false, nil
	}
	node.expanded = true
	if len(parents) == 0 {
		return true, nil
	}
	nodeID := node.commit.ID()
	node.parents = make([]object.ID, 0, len(parents))
	for _, p := range parents {
		pid := p.ID()
		if pNode, seen := nodes[pid]; seen {
			if !slices.Contains(node.parents, pid) {
				node.parents = append(node.parents, pid)
				pNode.children = append(pNode.children, nodeID)
			}
			if delta, changed := pNode.within.orWithDelta(node.within); changed && pNode.expanded {
				propagateWithin(nodes, pNode, delta, 0, nil)
			}
			continue
		}
		if hasActivePromisor {
			pPresent, pErr := gt.ProbePresent(ctx, p, true, false)
			if pErr != nil {
				return false, pErr
			}
			if !pPresent {
				continue
			}
		}
		pTime, pPresent, tErr := gt.CommitterTime(ctx, p, true, false)
		if tErr != nil {
			return false, tErr
		}
		if !pPresent {
			continue
		}
		pNode := &describeNode{
			commit:   p,
			children: []object.ID{nodeID},
			within:   node.within.clone(),
		}
		nodes[pid] = pNode
		node.parents = append(node.parents, pid)
		pq.Push(p, pTime)
	}
	if len(node.parents) > 1 {
		*sawMerge = true
	}
	return true, nil
}

func expandDescribeNodePhase2(
	ctx context.Context,
	gt *revision.GraphTracker,
	nodes map[object.ID]*describeNode,
	unmarked *[]*describeNode,
	marked *[]*describeNode,
	node *describeNode,
	firstParent bool,
	numCandidates int,
	sawMerge *bool,
	markedEpoch *int,
) (bool, error) {
	parents, present, err := gt.ExpandParents(ctx, node.commit, revision.ExpandParentsOptions{
		Started:         true,
		FirstParentOnly: firstParent,
		CheckCycles:     true,
	})
	if err != nil {
		return false, err
	}
	if !present {
		discardAbsentNode(nodes, node.commit.ID())
		return false, nil
	}
	node.expanded = true
	if len(parents) == 0 {
		return true, nil
	}
	nodeID := node.commit.ID()
	node.parents = make([]object.ID, 0, len(parents))
	for _, p := range parents {
		pid := p.ID()
		if pNode, seen := nodes[pid]; seen {
			addedEdge := false
			if !slices.Contains(node.parents, pid) {
				node.parents = append(node.parents, pid)
				pNode.children = append(pNode.children, nodeID)
				addedEdge = true
			}
			wasAll := pNode.within.hasAll(numCandidates)
			delta, changed := pNode.within.orWithDelta(node.within)
			epochBumped := false
			if changed {
				if !wasAll && pNode.within.hasAll(numCandidates) {
					*markedEpoch++
					epochBumped = true
				}
				if pNode.expanded {
					propagateWithin(nodes, pNode, delta, numCandidates, markedEpoch)
				}
			}
			// Attaching a new edge to an already-expanded node can complete
			// reverse reachability from earlier unmarked nodes to descendants
			// queued in markedQ; invalidate memoized failure checks so those
			// descendants can stop early.
			if addedEdge && pNode.expanded && !epochBumped {
				*markedEpoch++
			}
			continue
		}
		pPresent, pErr := gt.ProbePresent(ctx, p, true, false)
		if pErr != nil {
			return false, pErr
		}
		if !pPresent {
			continue
		}
		pNode := &describeNode{
			commit:      p,
			children:    []object.ID{nodeID},
			within:      node.within.clone(),
			failedEpoch: node.failedEpoch,
		}
		nodes[pid] = pNode
		node.parents = append(node.parents, pid)
		if pNode.within.hasAll(numCandidates) {
			*marked = append(*marked, pNode)
		} else {
			*unmarked = append(*unmarked, pNode)
		}
	}
	if len(node.parents) > 1 {
		*sawMerge = true
	}
	return true, nil
}

// Describe computes the canonical description and structured search result for
// commit over objs and refs according to opts.
func Describe(
	ctx context.Context,
	objs object.Reader,
	refs reference.Scanner,
	commit object.Commit,
	opts Options,
) (Result, error) {
	assertContext(ctx)

	expectedFmt, storeErr := validateReaderAndScanner(objs, refs)
	commitErr := validateCommitOperand("Commit", commit, &expectedFmt)
	if optErr := ValidateOptions(opts); optErr != nil {
		return Result{}, optErr
	}
	if storeErr != nil {
		return Result{}, storeErr
	}
	if commitErr != nil {
		return Result{}, commitErr
	}

	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	readCtx := promisor.WithoutFetch(ctx)
	gt := revision.NewGraphTracker()
	boundCommit, err := bindAndVerifyCommit(readCtx, objs, commit, gt)
	if err != nil {
		return Result{}, err
	}
	queryID := boundCommit.ID()

	inv, err := collectCandidateInventory(readCtx, objs, refs, opts.Scope, opts.Include, opts.Exclude, opts.AllowCustomRefNamespaces, expectedFmt, queryID)
	if err != nil {
		return Result{}, err
	}

	// Exact match on the queried commit wins before any ancestor walk.
	if exact, ok := inv.commitNames[queryID]; ok && isCandidateEligible(opts.Scope, exact.priority) {
		match := exact.toCandidateMatch(0, 1)
		candidates := []CandidateMatch{match}
		ident := match.DisplayName
		var abbrevStr string
		if match.TagNameMismatch || opts.Long {
			suffixTarget := queryID
			if match.Priority == PriorityAnnotatedTag {
				suffixTarget = match.ImmediateTargetID
			}
			abbrevStr, err = abbreviateTargetID(readCtx, objs, suffixTarget, opts, expectedFmt)
			if err != nil {
				return Result{}, err
			}
			ident = fmt.Sprintf("%s-0-g%s", ident, abbrevStr)
		}
		res := Result{
			Identifier:     ident,
			CommitID:       queryID,
			AbbreviatedID:  abbrevStr,
			Match:          &candidates[0],
			Distance:       0,
			Candidates:     candidates,
			VisitedCommits: 0,
			Shallow:        gt.Shallow(),
			PromisedCuts:   gt.PromisedCuts(),
		}
		if err := applyWorktreeStatus(ctx, opts, &res); err != nil {
			return Result{}, err
		}
		return res, nil
	}

	if opts.MaxCandidates == 0 {
		return Result{}, &CannotDescribeError{
			Subject: queryID,
			Reason:  ReasonNoExactMatch,
		}
	}

	eligibleCommitCount := 0
	for _, cand := range inv.commitNames {
		if isCandidateEligible(opts.Scope, cand.priority) {
			eligibleCommitCount++
		}
	}

	if len(inv.commitNames) == 0 && !opts.Fallback {
		return Result{}, &CannotDescribeError{
			Subject: queryID,
			Reason:  ReasonNoNames,
		}
	}

	startTime, present, err := gt.CommitterTime(readCtx, boundCommit, true, false)
	if err != nil {
		return Result{}, err
	}
	if !present {
		return Result{}, &promisor.PromisedError{ID: queryID}
	}

	if len(inv.commitNames) == 0 || (eligibleCommitCount == 0 && opts.Fallback) {
		abbrevStr, err := abbreviateTargetID(readCtx, objs, queryID, opts, expectedFmt)
		if err != nil {
			return Result{}, err
		}
		res := Result{
			Identifier:     abbrevStr,
			CommitID:       queryID,
			AbbreviatedID:  abbrevStr,
			Distance:       0,
			FallbackUsed:   true,
			VisitedCommits: 0,
			Shallow:        gt.Shallow(),
			PromisedCuts:   gt.PromisedCuts(),
		}
		if err := applyWorktreeStatus(ctx, opts, &res); err != nil {
			return Result{}, err
		}
		return res, nil
	}

	hasActivePromisor, err := promisor.HasActivePromisor(readCtx, objs)
	if err != nil {
		return Result{}, err
	}

	nodes := map[object.ID]*describeNode{
		queryID: {commit: boundCommit},
	}
	var pq describePrioQueue
	pq.Push(boundCommit, startTime)

	var (
		matches        []activeCandidate
		unannotatedCnt int
		visitedCommits int
		stoppedAtID    object.ID
		sawMerge       bool
	)

	// Phase 1: discover up to opts.MaxCandidates reachable eligible candidates
	// in descending committer-time order (respecting opts.FirstParent).
	for {
		if err := readCtx.Err(); err != nil {
			return Result{}, err
		}
		entry, ok := pq.Pop()
		if !ok {
			break
		}
		cid := entry.commit.ID()

		if eligibleCommitCount > 0 && len(matches) == eligibleCommitCount {
			pq.Push(entry.commit, entry.committerTime)
			break
		}
		if len(matches) == opts.MaxCandidates {
			stoppedAtID = cid
			pq.Push(entry.commit, entry.committerTime)
			break
		}

		visitedCommits++
		cNode := nodes[cid]

		admittedMatch := false
		countedUnannotated := false
		if known, hasName := inv.commitNames[cid]; hasName {
			if !isCandidateEligible(opts.Scope, known.priority) {
				unannotatedCnt++
				countedUnannotated = true
			} else {
				bit := len(matches)
				matches = append(matches, activeCandidate{
					cand:           known,
					discoveryOrder: bit + 1,
				})
				cNode.within.set(bit)
				admittedMatch = true
			}
		}

		// Once the discovery frontier is empty and this commit already lies
		// within every discovered candidate's ancestry, no unvisited commit can
		// be nearer than any discovered candidate, so candidate admission stops
		// here. If no merges were seen or every unmarked visited node reaches
		// this commit, DAG acyclicity also rules out any remaining distance
		// propagation; otherwise hand cNode to Phase 2 (marked as already
		// checked at epoch 1) so Phase 2 finishes propagation in linear time
		// without admitting further candidates.
		if len(matches) > 0 && pq.Len() == 0 && cNode.within.hasAll(len(matches)) {
			if !sawMerge || allUnmarkedReach(nodes, cid, len(matches)) {
				cNode.expanded = true
				break
			}
			cNode.failedEpoch = 1
			visitedCommits--
			pq.Push(entry.commit, entry.committerTime)
			break
		}

		expanded, err := expandDescribeNodePhase1(readCtx, gt, nodes, &pq, cNode, opts.FirstParent, hasActivePromisor, &sawMerge)
		if err != nil {
			return Result{}, err
		}
		if !expanded {
			visitedCommits--
			if admittedMatch {
				matches = matches[:len(matches)-1]
			}
			if countedUnannotated {
				unannotatedCnt--
			}
		}
	}

	if len(matches) == 0 {
		if opts.Fallback {
			abbrevStr, err := abbreviateTargetID(readCtx, objs, queryID, opts, expectedFmt)
			if err != nil {
				return Result{}, err
			}
			res := Result{
				Identifier:     abbrevStr,
				CommitID:       queryID,
				AbbreviatedID:  abbrevStr,
				Distance:       0,
				FallbackUsed:   true,
				VisitedCommits: visitedCommits,
				Shallow:        gt.Shallow(),
				PromisedCuts:   gt.PromisedCuts(),
			}
			if err := applyWorktreeStatus(ctx, opts, &res); err != nil {
				return Result{}, err
			}
			return res, nil
		}
		if unannotatedCnt > 0 {
			return Result{}, &CannotDescribeError{
				Subject:         queryID,
				Reason:          ReasonNoAnnotatedTags,
				UnannotatedSeen: unannotatedCnt,
			}
		}
		return Result{}, &CannotDescribeError{
			Subject: queryID,
			Reason:  ReasonNoNames,
		}
	}

	// Phase 2: finish exploring any remaining frontier commits outside the
	// intersection of all discovered candidates' ancestries, honoring
	// opts.FirstParent consistently. Drain unmarked commits first; once only
	// all-marked commits remain, skip any commit reached by every unmarked
	// visited node (which by DAG acyclicity cannot reach any unmarked node).
	numCandidates := len(matches)
	var unmarkedQ, markedQ []*describeNode
	for {
		entry, ok := pq.Pop()
		if !ok {
			break
		}
		n := nodes[entry.commit.ID()]
		if n.within.hasAll(numCandidates) {
			markedQ = append(markedQ, n)
		} else {
			unmarkedQ = append(unmarkedQ, n)
		}
	}

	markedEpoch := 1
	for len(unmarkedQ) > 0 || len(markedQ) > 0 {
		if err := readCtx.Err(); err != nil {
			return Result{}, err
		}
		if len(unmarkedQ) > 0 {
			cNode := unmarkedQ[0]
			unmarkedQ = unmarkedQ[1:]
			if cNode.within.hasAll(numCandidates) {
				markedQ = append(markedQ, cNode)
				continue
			}
			visitedCommits++
			expanded, err := expandDescribeNodePhase2(readCtx, gt, nodes, &unmarkedQ, &markedQ, cNode, opts.FirstParent, numCandidates, &sawMerge, &markedEpoch)
			if err != nil {
				return Result{}, err
			}
			if !expanded {
				visitedCommits--
			}
			continue
		}
		cNode := markedQ[0]
		markedQ = markedQ[1:]
		if !sawMerge {
			continue
		}
		if cNode.failedEpoch != markedEpoch || len(cNode.children) > 1 {
			if allUnmarkedReach(nodes, cNode.commit.ID(), numCandidates) {
				continue
			}
			cNode.failedEpoch = markedEpoch
		}
		visitedCommits++
		expanded, err := expandDescribeNodePhase2(readCtx, gt, nodes, &unmarkedQ, &markedQ, cNode, opts.FirstParent, numCandidates, &sawMerge, &markedEpoch)
		if err != nil {
			return Result{}, err
		}
		if !expanded {
			visitedCommits--
		}
	}

	// Phase 3: compute exact distance |reachable(query) \ reachable(cand)|
	// across all visited commits outside the common-ancestor intersection.
	for _, node := range nodes {
		if node.within.hasAll(numCandidates) {
			continue
		}
		for k := range matches {
			if !node.within.has(k) {
				matches[k].depth++
			}
		}
	}

	slices.SortFunc(matches, func(a, b activeCandidate) int {
		if c := cmp.Compare(a.depth, b.depth); c != 0 {
			return c
		}
		return cmp.Compare(a.discoveryOrder, b.discoveryOrder)
	})

	candidates := make([]CandidateMatch, len(matches))
	for i, m := range matches {
		candidates[i] = m.cand.toCandidateMatch(m.depth, m.discoveryOrder)
	}
	winner := &candidates[0]

	ident := winner.DisplayName
	var abbrevStr string
	if winner.TagNameMismatch || !opts.SuppressSuffix {
		abbrevStr, err = abbreviateTargetID(readCtx, objs, queryID, opts, expectedFmt)
		if err != nil {
			return Result{}, err
		}
		ident = fmt.Sprintf("%s-%d-g%s", ident, winner.Depth, abbrevStr)
	}

	res := Result{
		Identifier:     ident,
		CommitID:       queryID,
		AbbreviatedID:  abbrevStr,
		Match:          winner,
		Distance:       winner.Depth,
		Candidates:     candidates,
		VisitedCommits: visitedCommits,
		StoppedAt:      stoppedAtID,
		Shallow:        gt.Shallow(),
		PromisedCuts:   gt.PromisedCuts(),
	}
	if err := applyWorktreeStatus(ctx, opts, &res); err != nil {
		return Result{}, err
	}
	return res, nil
}

func isCandidateEligible(scope NameScope, prio CandidatePriority) bool {
	return scope == ScopeAllTags || scope == ScopeAllRefs || prio == PriorityAnnotatedTag
}
