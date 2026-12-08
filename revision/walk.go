package revision

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
)

// WalkOrder selects the commit emission order of a commit walk.
type WalkOrder uint8

const (
	// OrderDefault selects greatest committer time among pending commits,
	// breaking equal-time ties by earliest insertion.
	OrderDefault WalkOrder = iota
	// OrderDate yields no parent before any selected child, choosing greatest
	// committer time among ready commits.
	OrderDate
	// OrderAuthorDate yields no parent before any selected child, choosing
	// greatest author time among ready commits (with initial tips ranked by
	// default committer-time order).
	OrderAuthorDate
	// OrderTopological yields no parent before any selected child, choosing the
	// most recently made eligible commit first (with initial tips ranked by
	// default committer-time order).
	OrderTopological
	// OrderTopologyOnly yields no parent before any selected child, choosing
	// least breadth-first discovery rank without reading commit timestamps or
	// trees.
	OrderTopologyOnly
)

// Valid reports whether o is a recognized [WalkOrder].
func (o WalkOrder) Valid() bool {
	return o <= OrderTopologyOnly
}

// String returns the human-readable name of o.
func (o WalkOrder) String() string {
	switch o {
	case OrderDefault:
		return "default"
	case OrderDate:
		return "date"
	case OrderAuthorDate:
		return "author-date"
	case OrderTopological:
		return "topological"
	case OrderTopologyOnly:
		return "topology-only"
	default:
		return fmt.Sprintf("WalkOrder(%d)", uint8(o))
	}
}

// NoWalkMode controls whether a commit walk traverses ancestors or yields only
// the starting tips.
type NoWalkMode uint8

const (
	// NoWalkNone traverses reachable commit history (default).
	NoWalkNone NoWalkMode = iota
	// NoWalkSorted yields distinct starting tips sorted by descending committer
	// time (preserving caller order on ties) when no exclusion is present.
	NoWalkSorted
	// NoWalkUnsorted yields distinct starting tips in caller order when no
	// exclusion is present.
	NoWalkUnsorted
)

// Valid reports whether m is a recognized [NoWalkMode].
func (m NoWalkMode) Valid() bool {
	return m <= NoWalkUnsorted
}

// String returns the human-readable name of m.
func (m NoWalkMode) String() string {
	switch m {
	case NoWalkNone:
		return "none"
	case NoWalkSorted:
		return "sorted"
	case NoWalkUnsorted:
		return "unsorted"
	default:
		return fmt.Sprintf("NoWalkMode(%d)", uint8(m))
	}
}

// SymmetricSide identifies which side of a [SymmetricPair] reached an emitted
// non-boundary commit.
type SymmetricSide uint8

const (
	// SideNone indicates a walk outside symmetric-difference mode or a boundary commit.
	SideNone SymmetricSide = iota
	// SideLeft indicates a commit reached from the left side of a [SymmetricPair].
	SideLeft
	// SideRight indicates a commit reached from the right side of a [SymmetricPair].
	SideRight
)

// Valid reports whether s is a recognized [SymmetricSide].
func (s SymmetricSide) Valid() bool {
	return s <= SideRight
}

// String returns the human-readable name of s.
func (s SymmetricSide) String() string {
	switch s {
	case SideNone:
		return "none"
	case SideLeft:
		return "left"
	case SideRight:
		return "right"
	default:
		return fmt.Sprintf("SymmetricSide(%d)", uint8(s))
	}
}

// SideFilter restricts non-boundary results by symmetric traversal side.
// Combining SideFilterLeftOnly|SideFilterRightOnly is rejected by
// [ValidateWalkOptions].
type SideFilter uint8

const (
	// SideFilterNone retains commits from both sides of a symmetric difference.
	SideFilterNone SideFilter = 0
	// SideFilterLeftOnly retains only [SideLeft] non-boundary commits.
	SideFilterLeftOnly SideFilter = 1 << 0
	// SideFilterRightOnly retains only [SideRight] non-boundary commits.
	SideFilterRightOnly SideFilter = 1 << 1
)

// Valid reports whether f is a single valid [SideFilter] mode.
func (f SideFilter) Valid() bool {
	return f == SideFilterNone || f == SideFilterLeftOnly || f == SideFilterRightOnly
}

// String returns the human-readable name of f.
func (f SideFilter) String() string {
	switch f {
	case SideFilterNone:
		return "none"
	case SideFilterLeftOnly:
		return "left-only"
	case SideFilterRightOnly:
		return "right-only"
	default:
		return fmt.Sprintf("SideFilter(%d)", uint8(f))
	}
}

// PatchEquivalence controls stable patch-ID equivalence marking ("--cherry-mark")
// or omission ("--cherry-pick") across a [SymmetricPair]. Combining
// PatchEquivMark|PatchEquivOmit is rejected by [ValidateWalkOptions].
type PatchEquivalence uint8

const (
	// PatchEquivNone disables patch-ID equivalence comparison.
	PatchEquivNone PatchEquivalence = 0
	// PatchEquivMark retains patch-equivalent commits and sets PatchEquivalent on their entries.
	PatchEquivMark PatchEquivalence = 1 << 0
	// PatchEquivOmit omits commits whose stable patch ID matches a commit on the opposite symmetric side.
	PatchEquivOmit PatchEquivalence = 1 << 1
)

// Valid reports whether p is a single valid [PatchEquivalence] mode.
func (p PatchEquivalence) Valid() bool {
	return p == PatchEquivNone || p == PatchEquivMark || p == PatchEquivOmit
}

// String returns the human-readable name of p.
func (p PatchEquivalence) String() string {
	switch p {
	case PatchEquivNone:
		return "none"
	case PatchEquivMark:
		return "mark"
	case PatchEquivOmit:
		return "omit"
	default:
		return fmt.Sprintf("PatchEquivalence(%d)", uint8(p))
	}
}

// SymmetricPair specifies the left and right endpoints of a symmetric
// difference ("A...B").
type SymmetricPair struct {
	Left  object.Commit
	Right object.Commit
}

// SelectionCandidate supplies immutable candidate fields to a
// [SelectionPredicate] after built-in time, parent-count, and message filters
// and before skip/count limits and reversal.
type SelectionCandidate struct {
	Commit          object.Commit
	Parents         []object.Commit
	Side            SymmetricSide
	PatchEquivalent bool
	FollowedPath    string
	Reflog          *ReflogWalkInfo
}

// SelectionPredicate decides whether a candidate commit is emitted without
// suppressing parent descent.
type SelectionPredicate interface {
	SelectCommit(ctx context.Context, candidate SelectionCandidate) (bool, error)
}

// SelectionPredicateFunc adapts an ordinary function to [SelectionPredicate].
type SelectionPredicateFunc func(ctx context.Context, candidate SelectionCandidate) (bool, error)

// SelectCommit implements [SelectionPredicate].
func (f SelectionPredicateFunc) SelectCommit(ctx context.Context, candidate SelectionCandidate) (bool, error) {
	if f == nil {
		return true, nil
	}
	return f(ctx, candidate)
}

func hasSelectionPredicate(p SelectionPredicate) bool {
	if p == nil {
		return false
	}
	if fn, ok := p.(SelectionPredicateFunc); ok && fn == nil {
		return false
	}
	return true
}

// WalkOptions configures ordering, limits, filters, and history simplification
// for a commit walk using plain value option fields.
type WalkOptions struct {
	Order       WalkOrder
	FirstParent bool

	MinTime      opt.Val[int64]
	PruneMinTime bool
	MaxTime      opt.Val[int64]

	Skip        int
	MaxCount    opt.Val[int]
	OldestCount opt.Val[int]

	Reverse     bool
	Boundary    bool
	MaximalOnly bool
	NoWalk      NoWalkMode

	MinParents int
	MaxParents opt.Val[int]

	TrackSides       bool
	SideFilter       SideFilter
	PatchEquivalence PatchEquivalence

	MessageFilter *MessageFilter
	Predicate     SelectionPredicate

	PathSelector   diff.Selector
	Simplification SimplificationMode
	Sparse         bool
	RetainTreeSame bool
	DecorationIDs  []object.ID
	RewriteParents bool
	FullDiff       bool
	ShowPulls      bool
	RemoveEmpty    bool
	Follow         *FollowOptions

	AncestryPath    bool
	AncestryAnchors []object.Commit
}

// DefaultWalkOptions returns WalkOptions with default traversal settings.
func DefaultWalkOptions() WalkOptions {
	return WalkOptions{}
}

// WalkDefinition bundles the starting commits, excluded commits, optional
// symmetric pair, optional reference-history walk specification, and
// [WalkOptions] of a commit walk.
type WalkDefinition struct {
	Starts    []object.Commit
	Excludes  []object.Commit
	Symmetric *SymmetricPair
	Reflog    *ReflogWalk
	Options   WalkOptions
}

// WalkEntry represents one yielded commit and its requested walk decorations.
type WalkEntry struct {
	Commit           object.Commit
	Parents          []object.Commit
	OriginalParents  []object.Commit
	Boundary         bool
	TreeSame         bool
	Side             SymmetricSide
	PatchEquivalent  bool
	FollowedPath     string
	FollowSourcePath string
	Reflog           *ReflogWalkInfo
}

// WalkReport summarizes shallow-boundary and absent promised-commit cuts
// encountered by a completed [Walk].
type WalkReport struct {
	Shallow      bool
	PromisedCuts []PromisedCut
}

// ValidateWalkOptions checks standalone option invariants on opts. Cross-input
// invariants involving Starts, Excludes, Symmetric, and Reflog are checked by
// [ValidateWalkDefinition].
func ValidateWalkOptions(opts WalkOptions) error {
	if !opts.Order.Valid() {
		return &InvalidWalkOptionsError{Option: "Order", Reason: "unknown walk order"}
	}
	if !opts.Simplification.Valid() {
		return &InvalidWalkOptionsError{Option: "Simplification", Reason: "unknown simplification mode"}
	}
	if opts.RetainTreeSame {
		switch {
		case opts.Sparse:
			return &InvalidWalkOptionsError{Option: "RetainTreeSame", Reason: "RetainTreeSame cannot be combined with Sparse"}
		case opts.RewriteParents:
			return &InvalidWalkOptionsError{Option: "RetainTreeSame", Reason: "RetainTreeSame cannot be combined with RewriteParents"}
		case opts.Simplification == SimplifyMerges || opts.Simplification == SimplifyByDecoration:
			return &InvalidWalkOptionsError{Option: "RetainTreeSame", Reason: "RetainTreeSame cannot be combined with merge or decoration simplification"}
		case opts.Follow != nil:
			return &InvalidWalkOptionsError{Option: "RetainTreeSame", Reason: "RetainTreeSame cannot be combined with Follow"}
		}
	}
	if len(opts.DecorationIDs) > 0 && opts.Simplification != SimplifyByDecoration {
		return &InvalidWalkOptionsError{Option: "DecorationIDs", Reason: "DecorationIDs requires SimplifyByDecoration"}
	}
	if !opts.NoWalk.Valid() {
		return &InvalidWalkOptionsError{Option: "NoWalk", Reason: "unknown no-walk mode"}
	}
	if !opts.MinTime.IsSet() && opts.PruneMinTime {
		return &InvalidWalkOptionsError{Option: "MinTime", Reason: "PruneMinTime requires MinTime"}
	}
	if opts.Skip < 0 {
		return &InvalidWalkOptionsError{Option: "Skip", Reason: "negative skip count"}
	}
	if maxCount, ok := opts.MaxCount.Get(); ok && maxCount < 0 {
		return &InvalidWalkOptionsError{Option: "MaxCount", Reason: "negative maximum count"}
	}
	if oldestCount, ok := opts.OldestCount.Get(); ok && oldestCount < 0 {
		return &InvalidWalkOptionsError{Option: "OldestCount", Reason: "negative oldest count"}
	}
	if opts.MinParents < 0 {
		return &InvalidWalkOptionsError{Option: "MinParents", Reason: "negative minimum parent count"}
	}
	if maxParents, ok := opts.MaxParents.Get(); ok && maxParents < 0 {
		return &InvalidWalkOptionsError{Option: "MaxParents", Reason: "negative maximum parent count"}
	}
	if opts.SideFilter == (SideFilterLeftOnly | SideFilterRightOnly) {
		return &InvalidWalkOptionsError{Option: "SideFilter", Reason: "cannot select both left-only and right-only side filters"}
	}
	if !opts.SideFilter.Valid() {
		return &InvalidWalkOptionsError{Option: "SideFilter", Reason: "unknown side filter"}
	}
	if opts.PatchEquivalence == (PatchEquivMark | PatchEquivOmit) {
		return &InvalidWalkOptionsError{Option: "PatchEquivalence", Reason: "cannot combine patch-equivalence marking and omission"}
	}
	if !opts.PatchEquivalence.Valid() {
		return &InvalidWalkOptionsError{Option: "PatchEquivalence", Reason: "unknown patch-equivalence mode"}
	}
	if opts.OldestCount.IsSet() && (opts.Skip > 0 || opts.MaxCount.IsSet()) {
		return &InvalidWalkOptionsError{Option: "OldestCount", Reason: "oldest count cannot be combined with skip or maximum count"}
	}
	if opts.MaximalOnly && opts.Boundary {
		return &InvalidWalkOptionsError{Option: "MaximalOnly", Reason: "maximal-only cannot be combined with boundary reporting"}
	}
	if len(opts.AncestryAnchors) > 0 && !opts.AncestryPath {
		return &InvalidWalkOptionsError{Option: "AncestryAnchors", Reason: "AncestryAnchors requires AncestryPath"}
	}
	if opts.MessageFilter != nil && !opts.MessageFilter.Engine.Valid() {
		return &InvalidWalkOptionsError{Option: "MessageFilter.Engine", Reason: "unknown message pattern engine"}
	}
	if opts.Follow != nil {
		if err := validateFollowOptions(*opts.Follow, opts.PathSelector); err != nil {
			return err
		}
	}
	return nil
}

func validateFollowOptions(f FollowOptions, sel diff.Selector) error {
	if !f.MergeMode.Valid() {
		return &InvalidWalkOptionsError{Option: "Follow.MergeMode", Reason: "unknown follow merge mode"}
	}
	if f.Path == "" || strings.HasPrefix(f.Path, "/") || strings.HasSuffix(f.Path, "/") || strings.ContainsRune(f.Path, '\x00') {
		return &InvalidWalkOptionsError{Option: "Follow.Path", Reason: "rename following requires exactly one valid file path"}
	}
	parts := strings.Split(f.Path, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return &InvalidWalkOptionsError{Option: "Follow.Path", Reason: "invalid path component in follow path"}
		}
	}
	if f.MinimumScore < 0 || f.MinimumScore > 60000 {
		return &InvalidWalkOptionsError{Option: "Follow.MinimumScore", Reason: "minimum score out of [0, 60000]"}
	}
	if f.RenameLimit < 0 {
		return &InvalidWalkOptionsError{Option: "Follow.RenameLimit", Reason: "negative rename limit"}
	}
	if f.BreakOptions != nil {
		if _, _, err := diff.ValidateBreakOptions(*f.BreakOptions); err != nil {
			return &InvalidWalkOptionsError{Option: "Follow.BreakOptions", Reason: err.Error()}
		}
	}
	if sel != nil {
		if fn, ok := sel.(diff.SelectorFunc); !ok || fn != nil {
			if fpp, ok := diff.UnwrapSelectorAs[FollowPathProvider](sel); ok {
				specPath, disallowedMagic := fpp.FollowPathSpec()
				if disallowedMagic {
					return &InvalidWalkOptionsError{
						Option: "Follow",
						Reason: "unsupported pathspec magic for rename following",
					}
				}
				if specPath != f.Path {
					return &InvalidWalkOptionsError{
						Option: "Follow",
						Reason: "PathSelector path does not match Follow.Path",
					}
				}
			}
			if dap, ok := diff.UnwrapSelectorAs[diff.DepthAnchorProvider](sel); ok {
				hasWild, pos := dap.MaxDepthAnchors()
				if hasWild || len(pos) != 1 || pos[0] != f.Path {
					return &InvalidWalkOptionsError{
						Option: "Follow",
						Reason: "rename following requires exactly one non-wildcard path matching Follow.Path",
					}
				}
			}
		}
	}
	return nil
}

// ValidateWalkDefinition validates def ahead of commit ID/format checks,
// context cancellation, and repository reads.
func ValidateWalkDefinition(def WalkDefinition) error {
	opts := def.Options
	if err := ValidateWalkOptions(opts); err != nil {
		return err
	}
	if opts.TrackSides && def.Symmetric == nil {
		return &InvalidWalkOptionsError{Option: "TrackSides", Reason: "side reporting requires a symmetric pair"}
	}
	if opts.AncestryPath && len(opts.AncestryAnchors) == 0 && len(def.Excludes) == 0 && def.Symmetric == nil {
		return &InvalidWalkOptionsError{
			Option: "AncestryPath",
			Reason: "implicit ancestry-path requires an excluded tip or symmetric pair",
		}
	}
	isReflog := def.Reflog != nil
	if opts.MessageFilter.hasReflogConstraint() && !isReflog {
		return &InvalidWalkOptionsError{
			Option: "MessageFilter.ReflogPatterns",
			Reason: "reflog-message filter requires reference history traversal",
		}
	}
	if isReflog {
		if len(def.Starts) > 0 {
			return &InvalidWalkOptionsError{Option: "Reflog", Reason: "reference history walk cannot combine Reflog with Starts"}
		}
		if len(def.Excludes) > 0 || def.Symmetric != nil {
			return &InvalidWalkOptionsError{Option: "Reflog", Reason: "reference history walk cannot use excluded commits or symmetric pairs"}
		}
		if opts.SideFilter != SideFilterNone {
			return &InvalidWalkOptionsError{Option: "Reflog", Reason: "reference history walk cannot use side filters"}
		}
		if opts.PatchEquivalence != PatchEquivNone {
			return &InvalidWalkOptionsError{Option: "Reflog", Reason: "reference history walk cannot use patch-equivalence"}
		}
		if opts.AncestryPath {
			return &InvalidWalkOptionsError{Option: "Reflog", Reason: "reference history walk cannot use ancestry-path"}
		}
		if opts.Reverse {
			return &InvalidWalkOptionsError{Option: "Reflog", Reason: "reference history walk cannot use reversal"}
		}
		if err := validateReflogWalk(def.Reflog); err != nil {
			return err
		}
	}
	return nil
}

func validateWalkCommits(def WalkDefinition) (object.Format, error) {
	var expectedFmt object.Format
	for _, c := range def.Starts {
		if err := validateCommitArg(c, &expectedFmt); err != nil {
			return object.FormatUnset, err
		}
	}
	for _, c := range def.Excludes {
		if err := validateCommitArg(c, &expectedFmt); err != nil {
			return object.FormatUnset, err
		}
	}
	if def.Symmetric != nil {
		if err := validateCommitArg(def.Symmetric.Left, &expectedFmt); err != nil {
			return object.FormatUnset, err
		}
		if err := validateCommitArg(def.Symmetric.Right, &expectedFmt); err != nil {
			return object.FormatUnset, err
		}
	}
	for _, c := range def.Options.AncestryAnchors {
		if err := validateCommitArg(c, &expectedFmt); err != nil {
			return object.FormatUnset, err
		}
	}
	for _, id := range def.Options.DecorationIDs {
		if !id.Format().Valid() {
			return object.FormatUnset, &object.InvalidIDError{Format: id.Format()}
		}
		if !id.IsSet() || id.IsNull() {
			return object.FormatUnset, &object.InvalidLookupArgumentError{ID: id}
		}
		if !expectedFmt.Valid() {
			expectedFmt = id.Format()
		} else if id.Format() != expectedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: expectedFmt, Actual: id.Format(), ID: id}
		}
	}
	if def.Reflog != nil && def.Reflog.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](def.Reflog.Objects); ok && f.Format() != object.FormatUnset {
			rFmt := f.Format()
			if !rFmt.Valid() {
				return object.FormatUnset, &object.InvalidIDError{Format: rFmt}
			}
			if !expectedFmt.Valid() {
				expectedFmt = rFmt
			} else if rFmt != expectedFmt {
				return object.FormatUnset, &object.FormatMismatchError{Expected: expectedFmt, Actual: rFmt}
			}
		}
	}
	return expectedFmt, nil
}

// Collect executes [Walk] and collects all yielded entries into a slice.
func Collect(ctx context.Context, def WalkDefinition) ([]WalkEntry, WalkReport, error) {
	var entries []WalkEntry
	rep, err := Walk(ctx, def, func(entry WalkEntry) error {
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return nil, WalkReport{}, err
	}
	return entries, rep, nil
}

// WalkSeq adapts [Walk] into an [iter.Seq2] iterator paired with a report
// getter returning the [WalkReport] populated upon sequence completion.
func WalkSeq(ctx context.Context, def WalkDefinition) (iter.Seq2[WalkEntry, error], func() WalkReport) {
	assertContext(ctx)
	var latest WalkReport
	seq := func(yield func(WalkEntry, error) bool) {
		latest = WalkReport{}
		var errStopEarly = errorKindStopIter{}
		rep, err := Walk(ctx, def, func(entry WalkEntry) error {
			if !yield(entry, nil) {
				return errStopEarly
			}
			return nil
		})
		if err != nil {
			if _, stopped := err.(errorKindStopIter); stopped {
				return
			}
			yield(WalkEntry{}, err)
			return
		}
		latest = rep
	}
	reportFn := func() WalkReport {
		return WalkReport{
			Shallow:      latest.Shallow,
			PromisedCuts: slices.Clone(latest.PromisedCuts),
		}
	}
	return seq, reportFn
}

type errorKindStopIter struct{}

func (errorKindStopIter) Error() string { return "stop iteration" }

// Walk executes the commit walk described by def, invoking fn for each selected
// [WalkEntry] in order and returning a [WalkReport] upon completion.
func Walk(ctx context.Context, def WalkDefinition, fn func(WalkEntry) error) (WalkReport, error) {
	assertContext(ctx)
	if fn == nil {
		panic("revision: nil callback in Walk is misuse")
	}
	// 1. Validate options ahead of commit checks and cancellation.
	if err := ValidateWalkDefinition(def); err != nil {
		return WalkReport{}, err
	}
	// 2. Validate commit inputs ahead of cancellation and reads.
	if _, err := validateWalkCommits(def); err != nil {
		return WalkReport{}, err
	}
	// 3. Check cancellation before reads or callbacks.
	if err := ctx.Err(); err != nil {
		return WalkReport{}, err
	}

	tracker := newGraphTracker()
	return walkWithTracker(ctx, def, tracker, nil, fn)
}

func walkWithTracker(
	ctx context.Context,
	def WalkDefinition,
	tracker *graphTracker,
	onCollectedGraph func(preLimit []object.Commit, excludedSet map[object.ID]struct{}, parentsOf func(object.ID) []object.Commit),
	fn func(WalkEntry) error,
) (WalkReport, error) {
	ctx = shallow.WithQueryCache(ctx)
	opts := def.Options

	// Pre-inspect all supplied commit readers so Shallow is accurate even when
	// MaxCount=0 or early termination skips reaching a boundary commit.
	allInputCommits := make([]object.Commit, 0, len(def.Starts)+len(def.Excludes)+len(opts.AncestryAnchors)+2)
	allInputCommits = append(allInputCommits, def.Starts...)
	allInputCommits = append(allInputCommits, def.Excludes...)
	if def.Symmetric != nil {
		allInputCommits = append(allInputCommits, def.Symmetric.Left, def.Symmetric.Right)
	}
	allInputCommits = append(allInputCommits, opts.AncestryAnchors...)
	if err := inspectAllReaders(ctx, tracker, allInputCommits...); err != nil {
		return WalkReport{}, err
	}

	isReflog := def.Reflog != nil
	msgFilter, err := compileMessageFilter(ctx, opts.MessageFilter, isReflog)
	if err != nil {
		return WalkReport{}, err
	}

	if isReflog {
		return runReflogWalk(ctx, def, tracker, msgFilter, fn)
	}

	hasExclusions := len(def.Excludes) > 0 || def.Symmetric != nil
	if opts.NoWalk != NoWalkNone && !hasExclusions {
		return runNoWalk(ctx, def, tracker, msgFilter, fn)
	}

	useSimplifyMerges := opts.Simplification == SimplifyMerges || opts.Simplification == SimplifyByDecoration
	effectiveOrder := opts.Order
	if useSimplifyMerges && effectiveOrder == OrderDefault {
		effectiveOrder = OrderTopological
	}

	canStream := effectiveOrder == OrderDefault &&
		!hasExclusions &&
		!opts.AncestryPath &&
		!useSimplifyMerges &&
		!opts.MaximalOnly &&
		opts.SideFilter != SideFilterLeftOnly &&
		onCollectedGraph == nil

	if canStream {
		return runStreamingDefaultWalk(ctx, def, tracker, msgFilter, fn)
	}
	return runCollectedWalk(ctx, def, effectiveOrder, tracker, msgFilter, onCollectedGraph, fn)
}

func checkCandidateTimeBounds(sec int64, opts WalkOptions) bool {
	if minTime, ok := opts.MinTime.Get(); ok && sec < minTime {
		return false
	}
	if maxTime, ok := opts.MaxTime.Get(); ok && sec > maxTime {
		return false
	}
	return true
}

func checkParentCountBounds(parentCount int, opts WalkOptions) bool {
	if parentCount < opts.MinParents {
		return false
	}
	if maxParents, ok := opts.MaxParents.Get(); ok && parentCount > maxParents {
		return false
	}
	return true
}

func visibleOverlayParentCount(
	ctx context.Context,
	tracker *graphTracker,
	commit object.Commit,
	started bool,
) (int, error) {
	raw, present, err := tracker.loadRawParents(ctx, commit, started, false)
	if err != nil || !present {
		return 0, err
	}
	count := 0
	for _, p := range raw {
		ok, err := tracker.probeCommitPresent(ctx, p, started, false)
		if err != nil {
			return 0, err
		}
		if ok {
			count++
		}
	}
	return count, nil
}

func filterFirstParentExtraParents(
	ctx context.Context,
	tracker *graphTracker,
	parents []object.Commit,
) ([]object.Commit, error) {
	if len(parents) <= 1 {
		return slices.Clone(parents), nil
	}
	out := make([]object.Commit, 0, len(parents))
	out = append(out, parents[0])
	for _, p := range parents[1:] {
		keep, err := tracker.probeNonFollowedParentPromised(ctx, p, true, false)
		if err != nil {
			return nil, err
		}
		if keep {
			out = append(out, p)
		}
	}
	return out, nil
}

// runReflogWalk executes -g / --walk-reflogs traversal.
func runReflogWalk(
	ctx context.Context,
	def WalkDefinition,
	tracker *graphTracker,
	msgFilter *compiledMessageFilter,
	fn func(WalkEntry) error,
) (WalkReport, error) {
	opts := def.Options
	rw, err := newReflogWalker(ctx, def.Reflog.Starts, def.Reflog.Reflogs, def.Reflog.Objects, tracker)
	if err != nil {
		return WalkReport{}, err
	}

	if maxCount, ok := opts.MaxCount.Get(); ok && maxCount == 0 {
		return WalkReport{Shallow: tracker.shallow, PromisedCuts: tracker.promisedCuts()}, nil
	}

	var (
		skippedCount = 0
		emittedCount = 0
		collected    []WalkEntry
	)
	hasPred := hasSelectionPredicate(opts.Predicate)
	needParentBounds := opts.MinParents > 0 || opts.MaxParents.IsSet()

	for {
		if maxCount, ok := opts.MaxCount.Get(); ok && emittedCount >= maxCount {
			break
		}
		if err := ctx.Err(); err != nil {
			return WalkReport{}, err
		}
		commit, rInfo, ok, err := rw.next(ctx)
		if err != nil {
			return WalkReport{}, err
		}
		if !ok {
			break
		}

		// Time bounds compare against the reflog entry's moment.
		if !checkCandidateTimeBounds(rInfo.Entry.Committer.When.Seconds, opts) {
			continue
		}

		var overlayParents []object.Commit
		raw, pres, err := tracker.loadRawParents(ctx, commit, true, false)
		if err != nil {
			return WalkReport{}, err
		}
		if !pres {
			continue
		}
		if needParentBounds || opts.RewriteParents {
			for _, p := range raw {
				pOK, err := tracker.probeCommitPresent(ctx, p, true, false)
				if err != nil {
					return WalkReport{}, err
				}
				if pOK {
					overlayParents = append(overlayParents, p)
				}
			}
			if needParentBounds && !checkParentCountBounds(len(overlayParents), opts) {
				continue
			}
		} else {
			for _, p := range raw {
				keep, err := tracker.probeNonFollowedParentPromised(ctx, p, true, false)
				if err != nil {
					return WalkReport{}, err
				}
				if keep {
					overlayParents = append(overlayParents, p)
				}
			}
		}

		if msgFilter != nil {
			matched, err := msgFilter.matchesCommit(ctx, commit, rInfo)
			if err != nil {
				return WalkReport{}, err
			}
			if !matched {
				continue
			}
		}

		entry := WalkEntry{
			Commit:          commit,
			Parents:         slices.Clone(overlayParents),
			OriginalParents: slices.Clone(overlayParents),
			Reflog:          rInfo,
		}
		if hasPred {
			keep, err := opts.Predicate.SelectCommit(ctx, SelectionCandidate{
				Commit:  commit,
				Parents: slices.Clone(entry.Parents),
				Reflog:  rInfo,
			})
			if err != nil {
				return WalkReport{}, object.AttachSourceErrorID(commit.ID(), err)
			}
			if !keep {
				continue
			}
		}

		if opts.OldestCount.IsSet() {
			collected = append(collected, entry)
			continue
		}
		if skippedCount < opts.Skip {
			skippedCount++
			continue
		}
		emittedCount++
		if err := ctx.Err(); err != nil {
			return WalkReport{}, err
		}
		if err := fn(entry); err != nil {
			return WalkReport{}, err
		}
	}

	if oldestCount, ok := opts.OldestCount.Get(); ok {
		if oldestCount == 0 {
			collected = nil
		} else if len(collected) > oldestCount {
			collected = collected[len(collected)-oldestCount:]
		}
		for _, entry := range collected {
			if err := ctx.Err(); err != nil {
				return WalkReport{}, err
			}
			if err := fn(entry); err != nil {
				return WalkReport{}, err
			}
		}
	}

	return WalkReport{
		Shallow:      tracker.shallow,
		PromisedCuts: tracker.promisedCuts(),
	}, nil
}

// runNoWalk executes --no-walk={sorted,unsorted} when no excluded commits are
// present.
func runNoWalk(
	ctx context.Context,
	def WalkDefinition,
	tracker *graphTracker,
	msgFilter *compiledMessageFilter,
	fn func(WalkEntry) error,
) (WalkReport, error) {
	opts := def.Options
	seen := make(map[object.ID]struct{}, len(def.Starts))
	tips := make([]object.Commit, 0, len(def.Starts))
	needTime := opts.NoWalk == NoWalkSorted || opts.MinTime.IsSet() || opts.MaxTime.IsSet()

	for _, c := range def.Starts {
		if _, dup := seen[c.ID()]; dup {
			continue
		}
		seen[c.ID()] = struct{}{}
		// Verify tip presence (cutting absent promised tips) without traversing ancestors.
		raw, pres, err := tracker.loadRawParents(ctx, c, true, false)
		if err != nil {
			return WalkReport{}, err
		}
		if !pres {
			continue
		}
		// Check immediate self-loop on read tip.
		edges := make([]object.ID, 0, len(raw))
		for _, p := range raw {
			edges = append(edges, p.ID())
		}
		if err := tracker.recordReadVertex(c.ID(), edges, true); err != nil {
			return WalkReport{}, err
		}
		if needTime {
			if _, pres, err := tracker.getCommitterTime(ctx, c, true, false); err != nil {
				return WalkReport{}, err
			} else if !pres {
				continue
			}
		}
		tips = append(tips, c)
	}

	if opts.SideFilter == SideFilterLeftOnly {
		return WalkReport{
			Shallow:      tracker.shallow,
			PromisedCuts: tracker.promisedCuts(),
		}, nil
	}

	if opts.NoWalk == NoWalkSorted {
		sortCommitsByDateDesc(tracker, tips)
	}

	se := newSimpEngine(
		tracker,
		opts,
		func(object.ID) bool { return true },
		func(object.ID) bool { return false },
	)

	displayedParentsMap := make(map[object.ID][]object.Commit, len(tips))
	originalParentsMap := make(map[object.ID][]object.Commit, len(tips))
	selected := make([]object.Commit, 0, len(tips))
	for _, c := range tips {
		cid := c.ID()
		if se.prune {
			if _, err := se.simplifyCommitAtVisit(ctx, c); err != nil {
				return WalkReport{}, err
			}
			if !se.shouldShowSimplified(c) {
				continue
			}
			st := se.stateFor(c)
			origP := slices.Clone(st.parents)
			if st.hasSavedParents {
				origP = slices.Clone(st.savedParents)
			}
			if opts.FirstParent && len(origP) > 1 {
				var err error
				origP, err = filterFirstParentExtraParents(ctx, tracker, origP)
				if err != nil {
					return WalkReport{}, err
				}
			}
			dispP := slices.Clone(origP)
			if opts.RewriteParents {
				if !se.dense {
					if opts.FirstParent && len(dispP) > 1 {
						dispP = slices.Clone(dispP[:1])
					}
				} else {
					if se.fullDiff && !st.hasSavedParents {
						st.savedParents = slices.Clone(st.parents)
						st.hasSavedParents = true
					}
					limit := st.parents
					if opts.FirstParent && len(limit) > 1 {
						limit = limit[:1]
					}
					rewritten := make([]object.Commit, 0, len(limit))
					dedup := make(map[object.ID]struct{}, len(limit))
					for _, p := range limit {
						cur := p
						drop := false
						for {
							if err := ctx.Err(); err != nil {
								return WalkReport{}, err
							}
							pst, err := se.simplifyCommitAtVisit(ctx, cur)
							if err != nil {
								return WalkReport{}, err
							}
							if pst == nil {
								drop = true
								break
							}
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
						if _, dup := dedup[cur.ID()]; dup {
							continue
						}
						dedup[cur.ID()] = struct{}{}
						rewritten = append(rewritten, cur)
					}
					st.parents = rewritten
					dispP = slices.Clone(rewritten)
				}
			}
			originalParentsMap[cid] = origP
			displayedParentsMap[cid] = dispP
		} else {
			raw := tracker.rawParents[cid]
			visP := make([]object.Commit, 0, len(raw))
			for _, p := range raw {
				keep, err := tracker.probeNonFollowedParentPromised(ctx, p, true, false)
				if err != nil {
					return WalkReport{}, err
				}
				if keep {
					visP = append(visP, p)
				}
			}
			originalParentsMap[cid] = visP
			displayedParentsMap[cid] = slices.Clone(visP)
		}
		selected = append(selected, c)
	}

	var sideLookup func(object.ID) SymmetricSide
	if opts.SideFilter == SideFilterRightOnly {
		sideLookup = func(object.ID) SymmetricSide { return SideRight }
	}

	return emitFilteredSequenceWithMaps(
		ctx,
		def,
		OrderDefault,
		tracker,
		se,
		selected,
		displayedParentsMap,
		originalParentsMap,
		sideLookup,
		nil,
		msgFilter,
		fn,
	)
}

// runStreamingDefaultWalk implements true incremental OrderDefault traversal
// without collecting the full graph upfront (and streaming single-parent
// TREESAME rewriting).
func runStreamingDefaultWalk(
	ctx context.Context,
	def WalkDefinition,
	tracker *graphTracker,
	msgFilter *compiledMessageFilter,
	fn func(WalkEntry) error,
) (WalkReport, error) {
	opts := def.Options
	noExcluded := func(object.ID) bool { return false }
	allRelevant := func(object.ID) bool { return true }
	se := newSimpEngine(tracker, opts, allRelevant, noExcluded)

	var ft *followTracker
	if opts.Follow != nil {
		ft = newFollowTracker(*opts.Follow)
	}

	// Deduplicate positive starting tips in caller order, read committer times,
	// and insert in stable descending committer-time order.
	seen := make(map[object.ID]struct{}, len(def.Starts))
	initialTips := make([]object.Commit, 0, len(def.Starts))
	for _, c := range def.Starts {
		cid := c.ID()
		if _, dup := seen[cid]; dup {
			continue
		}
		seen[cid] = struct{}{}
		_, pres, err := tracker.getCommitterTime(ctx, c, true, false)
		if err != nil {
			return WalkReport{}, err
		}
		if !pres {
			continue
		}
		initialTips = append(initialTips, c)
	}
	sortCommitsByDateDesc(tracker, initialTips)

	pq := newCommitPrioQueue(func(a, b object.Commit) int {
		return cmp.Compare(tracker.committerTime[b.ID()], tracker.committerTime[a.ID()])
	})
	for _, tip := range initialTips {
		pq.Put(tip)
	}

	if maxCount, ok := opts.MaxCount.Get(); ok && maxCount == 0 {
		return WalkReport{Shallow: tracker.shallow, PromisedCuts: tracker.promisedCuts()}, nil
	}

	added := make(map[object.ID]struct{}, len(initialTips))
	needParentBounds := opts.MinParents > 0 || opts.MaxParents.IsSet()
	hasPred := hasSelectionPredicate(opts.Predicate)

	processCommitParentsIntoQueue := func(c object.Commit, targetQ *commitPrioQueue) (*commitSimpState, error) {
		cid := c.ID()
		if _, done := added[cid]; done {
			return se.stateFor(c), nil
		}
		added[cid] = struct{}{}

		st, err := se.simplifyCommitAtVisit(ctx, c)
		if err != nil {
			return nil, err
		}
		if st == nil {
			return &commitSimpState{}, nil
		}
		limit := st.parents
		if opts.FirstParent && len(limit) > 1 {
			limit = limit[:1]
		}
		for _, p := range limit {
			pid := p.ID()
			if _, seenP := seen[pid]; seenP {
				continue
			}
			_, pres, err := tracker.getCommitterTime(ctx, p, true, false)
			if err != nil {
				return nil, err
			}
			if !pres {
				continue
			}
			seen[pid] = struct{}{}
			if targetQ != nil {
				targetQ.Put(p)
			}
		}
		return st, nil
	}

	// rewriteParentsStreaming rewrites TREESAME single-parent chains incrementally,
	// merging newly discovered ancestors from a local tmpQueue into pq.
	rewriteParentsStreaming := func(c object.Commit, st *commitSimpState, origParents []object.Commit) ([]object.Commit, error) {
		if !se.prune {
			return slices.Clone(origParents), nil
		}
		if !se.dense {
			if opts.FirstParent && len(origParents) > 1 {
				return slices.Clone(origParents[:1]), nil
			}
			return slices.Clone(origParents), nil
		}
		if se.fullDiff && !st.hasSavedParents {
			st.savedParents = slices.Clone(st.parents)
			st.hasSavedParents = true
		}

		limit := st.parents
		if opts.FirstParent && len(limit) > 1 {
			limit = limit[:1]
		}
		out := make([]object.Commit, 0, len(limit))
		dedup := make(map[object.ID]struct{}, len(limit))

		for _, p := range limit {
			tmpQ := newCommitPrioQueue(func(a, b object.Commit) int {
				return cmp.Compare(tracker.committerTime[b.ID()], tracker.committerTime[a.ID()])
			})
			cur := p
			drop := false
			for {
				pst, err := processCommitParentsIntoQueue(cur, tmpQ)
				if err != nil {
					return nil, err
				}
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
			for {
				item, ok := tmpQ.Get()
				if !ok {
					break
				}
				pq.Put(item)
			}
			if drop {
				continue
			}
			if _, dup := dedup[cur.ID()]; dup {
				continue
			}
			dedup[cur.ID()] = struct{}{}
			out = append(out, cur)
		}
		st.parents = out
		return slices.Clone(out), nil
	}

	bufferOutput := opts.Boundary || opts.Reverse || opts.OldestCount.IsSet()
	var entrySide SymmetricSide
	if opts.SideFilter == SideFilterRightOnly {
		entrySide = SideRight
	}

	skippedCount := 0
	emittedCount := 0
	var buffered []WalkEntry

	for {
		if maxCount, ok := opts.MaxCount.Get(); ok && emittedCount >= maxCount {
			break
		}
		if err := ctx.Err(); err != nil {
			return WalkReport{}, err
		}
		c, ok := pq.Get()
		if !ok {
			break
		}
		cTime := tracker.committerTime[c.ID()]
		if minTime, hasMin := opts.MinTime.Get(); hasMin && opts.PruneMinTime && cTime < minTime {
			continue
		}

		st, err := processCommitParentsIntoQueue(c, pq)
		if err != nil {
			return WalkReport{}, err
		}

		if !checkCandidateTimeBounds(cTime, opts) {
			continue
		}

		if needParentBounds {
			pCount, err := visibleOverlayParentCount(ctx, tracker, c, true)
			if err != nil {
				return WalkReport{}, err
			}
			if !checkParentCountBounds(pCount, opts) {
				continue
			}
		}

		if msgFilter != nil {
			matched, err := msgFilter.matchesCommit(ctx, c, nil)
			if err != nil {
				return WalkReport{}, err
			}
			if !matched {
				continue
			}
		}

		if !se.shouldShowSimplified(c) {
			continue
		}

		origParents := slices.Clone(st.parents)
		if st.hasSavedParents {
			origParents = slices.Clone(st.savedParents)
		}
		if opts.FirstParent && len(origParents) > 1 {
			origParents, err = filterFirstParentExtraParents(ctx, tracker, origParents)
			if err != nil {
				return WalkReport{}, err
			}
		}

		var (
			followedPath string
			sourcePath   string
		)
		if ft != nil {
			shown, fPath, sPath, err := ft.stepCommit(ctx, c, origParents)
			if err != nil {
				return WalkReport{}, err
			}
			if !shown {
				continue
			}
			followedPath = fPath
			sourcePath = sPath
		}

		dispParents := slices.Clone(origParents)
		if opts.RewriteParents {
			dispParents, err = rewriteParentsStreaming(c, st, origParents)
			if err != nil {
				return WalkReport{}, err
			}
		}

		if hasPred {
			keep, err := opts.Predicate.SelectCommit(ctx, SelectionCandidate{
				Commit:       c,
				Parents:      slices.Clone(dispParents),
				Side:         entrySide,
				FollowedPath: followedPath,
			})
			if err != nil {
				return WalkReport{}, object.AttachSourceErrorID(c.ID(), err)
			}
			if !keep {
				continue
			}
		}

		entry := WalkEntry{
			Commit:           c,
			Parents:          dispParents,
			OriginalParents:  origParents,
			TreeSame:         se != nil && se.prune && st != nil && st.treesame,
			Side:             entrySide,
			FollowedPath:     followedPath,
			FollowSourcePath: sourcePath,
		}

		if opts.OldestCount.IsSet() {
			buffered = append(buffered, entry)
			continue
		}

		if skippedCount < opts.Skip {
			skippedCount++
			continue
		}

		emittedCount++
		if bufferOutput {
			buffered = append(buffered, entry)
			continue
		}

		if err := ctx.Err(); err != nil {
			return WalkReport{}, err
		}
		if err := fn(entry); err != nil {
			return WalkReport{}, err
		}
	}

	if bufferOutput {
		if oldestCount, ok := opts.OldestCount.Get(); ok {
			if oldestCount == 0 {
				buffered = nil
			} else if len(buffered) > oldestCount {
				buffered = buffered[len(buffered)-oldestCount:]
			}
		}
		if opts.Boundary && len(buffered) > 0 {
			boundaries, err := buildBoundaryEntries(
				ctx,
				buffered,
				OrderDefault,
				opts.RewriteParents && se.prune,
				tracker,
			)
			if err != nil {
				return WalkReport{}, err
			}
			buffered = append(buffered, boundaries...)
		}
		if opts.Reverse {
			slices.Reverse(buffered)
		}
		for _, entry := range buffered {
			if err := ctx.Err(); err != nil {
				return WalkReport{}, err
			}
			if err := fn(entry); err != nil {
				return WalkReport{}, err
			}
		}
	}

	return WalkReport{
		Shallow:      tracker.shallow,
		PromisedCuts: tracker.promisedCuts(),
	}, nil
}

// runCollectedWalk handles exact exclusions, symmetric pairs, non-default
// orders, simplify-merges, ancestry-path, maximal-only, oldest-count, boundary
// derivation, and reversal.
func runCollectedWalk(
	ctx context.Context,
	def WalkDefinition,
	effectiveOrder WalkOrder,
	tracker *graphTracker,
	msgFilter *compiledMessageFilter,
	onCollectedGraph func(preLimit []object.Commit, excludedSet map[object.ID]struct{}, parentsOf func(object.ID) []object.Commit),
	fn func(WalkEntry) error,
) (WalkReport, error) {
	opts := def.Options
	topologyOnly := effectiveOrder == OrderTopologyOnly &&
		!opts.MinTime.IsSet() &&
		!opts.MaxTime.IsSet()

	// 1. Build exact excluded set and excludedTips set.
	excludeSeeds := make([]object.Commit, 0, len(def.Excludes)+2)
	for _, ex := range def.Excludes {
		excludeSeeds = append(excludeSeeds, ex)
	}
	if def.Symmetric != nil {
		// Symmetric exclusion uses topology-only best common ancestors (accelerated via generations when sound).
		bases, err := unorderedMergeBasesWithTracker(ctx, tracker, def.Symmetric.Left, []object.Commit{def.Symmetric.Right})
		if err != nil {
			return WalkReport{}, err
		}
		excludeSeeds = append(excludeSeeds, bases...)
	}

	var (
		excludedTips    map[object.ID]struct{}
		excludedSet     map[object.ID]struct{}
		trueExcludedSet map[object.ID]struct{}
		lazyExcl        *lazyAncestorSet
	)
	if onCollectedGraph != nil {
		var err error
		excludedSet, err = expandAllReachable(ctx, tracker, excludeSeeds, false, true)
		if err != nil {
			return WalkReport{}, err
		}
		trueExcludedSet = maps.Clone(excludedSet)
		excludedTips = make(map[object.ID]struct{}, len(excludeSeeds))
		for _, ex := range excludeSeeds {
			if _, visible := excludedSet[ex.ID()]; visible {
				excludedTips[ex.ID()] = struct{}{}
			}
		}
	} else {
		lazyExcl = newLazyAncestorSet(tracker, true)
		if err := lazyExcl.add(ctx, excludeSeeds...); err != nil {
			return WalkReport{}, err
		}
		excludedSet = lazyExcl.members
		excludedTips = lazyExcl.seedVisible
	}

	ensureExcluded := func(c object.Commit) error {
		if lazyExcl == nil {
			return nil
		}
		_, err := lazyExcl.contains(ctx, c)
		return err
	}
	ensureExcludedWithParents := func(c object.Commit) error {
		if lazyExcl == nil {
			return nil
		}
		if _, err := lazyExcl.contains(ctx, c); err != nil {
			return err
		}
		raw, pres, err := tracker.loadRawParents(ctx, c, true, false)
		if err != nil || !pres {
			return err
		}
		for _, p := range raw {
			if _, err := lazyExcl.contains(ctx, p); err != nil {
				return err
			}
		}
		return nil
	}

	isExcluded := func(id object.ID) bool {
		_, ok := excludedSet[id]
		return ok
	}
	// Exact parent relevance with excluded-tip exception.
	isRelevant := func(id object.ID) bool {
		if _, isTip := excludedTips[id]; isTip {
			return true
		}
		return !isExcluded(id)
	}

	se := newSimpEngine(tracker, opts, isRelevant, isExcluded)

	// 2. Assemble positive starting tips (preserving symmetric Left before Right, then Starts).
	type seededTip struct {
		commit object.Commit
		left   bool
	}
	var rawPosTips []seededTip
	if def.Symmetric != nil {
		rawPosTips = append(rawPosTips,
			seededTip{commit: def.Symmetric.Left, left: true},
			seededTip{commit: def.Symmetric.Right, left: false},
		)
	}
	for _, s := range def.Starts {
		rawPosTips = append(rawPosTips, seededTip{commit: s, left: false})
	}

	leftSide := make(map[object.ID]bool)
	seenTip := make(map[object.ID]struct{}, len(rawPosTips))
	posTips := make([]object.Commit, 0, len(rawPosTips))
	for _, st := range rawPosTips {
		id := st.commit.ID()
		if st.left {
			leftSide[id] = true
		}
		if _, dup := seenTip[id]; dup {
			continue
		}
		seenTip[id] = struct{}{}
		// Probe tip even when excluded so missing/corrupt tips are never skipped.
		_, pres, err := tracker.expandCommitTopology(ctx, st.commit, true, false, opts.FirstParent, true)
		if err != nil {
			return WalkReport{}, err
		}
		if !pres {
			continue
		}
		if err := ensureExcluded(st.commit); err != nil {
			return WalkReport{}, err
		}
		if isExcluded(id) {
			continue
		}
		posTips = append(posTips, st.commit)
	}

	// 3. Traverse positive subgraph according to effectiveOrder.
	var (
		ordered       []object.Commit
		reachedPosSet = make(map[object.ID]struct{})
	)

	if effectiveOrder == OrderTopologyOnly {
		// Breadth-first discovery rank without reading timestamps.
		rank := make(map[object.ID]int, len(posTips))
		nextRank := 0
		bfsQueue := make([]object.Commit, 0, len(posTips))
		for _, tip := range posTips {
			rank[tip.ID()] = nextRank
			nextRank++
			bfsQueue = append(bfsQueue, tip)
		}
		var bfsVertices []object.Commit
		for head := 0; head < len(bfsQueue); head++ {
			cur := bfsQueue[head]
			bfsQueue[head] = nil
			cid := cur.ID()
			if _, done := reachedPosSet[cid]; done {
				continue
			}
			if !topologyOnly {
				cTime, pres, err := tracker.getCommitterTime(ctx, cur, true, false)
				if err != nil {
					return WalkReport{}, err
				}
				if !pres {
					continue
				}
				if minTime, hasMin := opts.MinTime.Get(); hasMin && opts.PruneMinTime && cTime < minTime {
					excludedSet[cid] = struct{}{}
					continue
				}
			}
			if err := ensureExcludedWithParents(cur); err != nil {
				return WalkReport{}, err
			}
			st, err := se.simplifyCommitAtVisit(ctx, cur)
			if err != nil {
				return WalkReport{}, err
			}
			reachedPosSet[cid] = struct{}{}
			bfsVertices = append(bfsVertices, cur)

			isLeft := leftSide[cid]
			limit := st.parents
			if opts.FirstParent && len(limit) > 1 {
				limit = limit[:1]
			}
			for _, p := range limit {
				pid := p.ID()
				pPres, err := tracker.probeCommitPresent(ctx, p, true, false)
				if err != nil {
					return WalkReport{}, err
				}
				if !pPres || isExcluded(pid) {
					continue
				}
				if isLeft {
					leftSide[pid] = true
				}
				if _, hasRank := rank[pid]; !hasRank {
					rank[pid] = nextRank
					nextRank++
					bfsQueue = append(bfsQueue, p)
				}
			}
		}

		// Topological order choosing least discovery rank among eligible vertices.
		ordered = sortByTopologyRank(bfsVertices, se, opts.FirstParent, reachedPosSet, rank)
	} else {
		// Default-order exploration to discover positive subgraph and propagate symmetric left marks.
		validPosTips := make([]object.Commit, 0, len(posTips))
		for _, tip := range posTips {
			if _, pres, err := tracker.getCommitterTime(ctx, tip, true, false); err != nil {
				return WalkReport{}, err
			} else if pres {
				validPosTips = append(validPosTips, tip)
			}
		}
		sortCommitsByDateDesc(tracker, validPosTips)

		pq := newCommitPrioQueue(func(a, b object.Commit) int {
			return cmp.Compare(tracker.committerTime[b.ID()], tracker.committerTime[a.ID()])
		})
		enqueued := make(map[object.ID]struct{}, len(validPosTips))
		for _, tip := range validPosTips {
			enqueued[tip.ID()] = struct{}{}
			pq.Put(tip)
		}

		var defaultSeq []object.Commit
		for {
			cur, ok := pq.Get()
			if !ok {
				break
			}
			cid := cur.ID()
			if _, done := reachedPosSet[cid]; done {
				continue
			}
			cTime := tracker.committerTime[cid]
			if minTime, hasMin := opts.MinTime.Get(); hasMin && opts.PruneMinTime && cTime < minTime {
				// Pruned commit and ancestors reachable only through it are omitted;
				// mark pruned commit excluded for parent relevance / rewriting.
				excludedSet[cid] = struct{}{}
				continue
			}
			if err := ensureExcludedWithParents(cur); err != nil {
				return WalkReport{}, err
			}
			st, err := se.simplifyCommitAtVisit(ctx, cur)
			if err != nil {
				return WalkReport{}, err
			}
			reachedPosSet[cid] = struct{}{}
			defaultSeq = append(defaultSeq, cur)

			isLeft := leftSide[cid]
			limit := st.parents
			if opts.FirstParent && len(limit) > 1 {
				limit = limit[:1]
			}
			for _, p := range limit {
				pid := p.ID()
				if isExcluded(pid) {
					continue
				}
				_, pres, err := tracker.getCommitterTime(ctx, p, true, false)
				if err != nil {
					return WalkReport{}, err
				}
				if !pres {
					continue
				}
				if isLeft {
					leftSide[pid] = true
				}
				if _, seen := enqueued[pid]; !seen {
					enqueued[pid] = struct{}{}
					pq.Put(p)
				}
			}
		}

		// Re-evaluate full-history TREESAME if PruneMinTime marked any parent uninteresting.
		if opts.MinTime.IsSet() && opts.PruneMinTime && !se.simplifyHistory && !opts.FirstParent {
			for _, c := range defaultSeq {
				se.recomputeTreeSame(se.stateFor(c))
			}
		}

		switch effectiveOrder {
		case OrderDefault:
			ordered = defaultSeq
		case OrderDate, OrderAuthorDate, OrderTopological:
			if effectiveOrder == OrderAuthorDate {
				for _, c := range defaultSeq {
					if _, _, err := tracker.getAuthorTime(ctx, c, true, false); err != nil {
						return WalkReport{}, err
					}
				}
			}
			ordered = sortInGitTopologicalOrder(defaultSeq, se, tracker, opts.FirstParent, reachedPosSet, effectiveOrder)
		}
	}

	// Compute strict ancestors among all positively reached commits BEFORE
	// simplify-merges or ancestry-path removes vertices, for MaximalOnly.
	var nonMaximalSet map[object.ID]struct{}
	if opts.MaximalOnly {
		nonMaximalSet = computeNonMaximalInPositive(ordered, se, opts.FirstParent, reachedPosSet)
	}

	// 4. Simplify-merges bottom-up parent and commit replacement.
	if se.simplifyMerges {
		var err error
		ordered, err = se.runSimplifyMerges(ctx, ordered)
		if err != nil {
			return WalkReport{}, err
		}
	}

	// 5. Exact ancestry-path filtering.
	if opts.AncestryPath || len(opts.AncestryAnchors) > 0 {
		var err error
		ordered, err = filterExactAncestryPath(ctx, ordered, opts, tracker, se, excludedTips)
		if err != nil {
			return WalkReport{}, err
		}
	}

	// 6. MaximalOnly filter.
	if opts.MaximalOnly && len(nonMaximalSet) > 0 {
		filtered := ordered[:0]
		for _, c := range ordered {
			if _, nonMax := nonMaximalSet[c.ID()]; !nonMax {
				filtered = append(filtered, c)
			}
		}
		ordered = filtered
	}

	// 7. Dense TREESAME omission + collected parent rewriting.
	displayedParentsMap := make(map[object.ID][]object.Commit, len(ordered))
	originalParentsMap := make(map[object.ID][]object.Commit, len(ordered))
	selected := make([]object.Commit, 0, len(ordered))
	for _, c := range ordered {
		if !se.shouldShowSimplified(c) {
			continue
		}
		st := se.stateFor(c)
		origP := st.parents
		if st.hasSavedParents {
			origP = st.savedParents
		}
		if opts.FirstParent && len(origP) > 1 {
			var err error
			origP, err = filterFirstParentExtraParents(ctx, tracker, origP)
			if err != nil {
				return WalkReport{}, err
			}
		}
		originalParentsMap[c.ID()] = origP
		if opts.RewriteParents && se.prune {
			rewP, err := se.rewriteDisplayedParentsCollected(ctx, c)
			if err != nil {
				return WalkReport{}, err
			}
			displayedParentsMap[c.ID()] = rewP
		} else {
			displayedParentsMap[c.ID()] = origP
		}
		selected = append(selected, c)
	}

	// 8. Patch-equivalence marking/omission & side filters (applied to collected
	// selected set BEFORE time, parent-count, message, and count filters!).
	var patchEquivSet map[object.ID]bool
	if opts.PatchEquivalence != PatchEquivNone && def.Symmetric != nil {
		var err error
		patchEquivSet, err = computePatchEquivalentSet(ctx, selected, leftSide, tracker, opts.PathSelector)
		if err != nil {
			return WalkReport{}, err
		}
		if opts.PatchEquivalence == PatchEquivOmit {
			kept := selected[:0]
			for _, c := range selected {
				if !patchEquivSet[c.ID()] {
					kept = append(kept, c)
				}
			}
			selected = kept
		}
	}

	if opts.SideFilter != SideFilterNone {
		kept := selected[:0]
		for _, c := range selected {
			isLeft := def.Symmetric != nil && leftSide[c.ID()]
			if opts.SideFilter == SideFilterLeftOnly && isLeft {
				kept = append(kept, c)
			} else if opts.SideFilter == SideFilterRightOnly && !isLeft {
				kept = append(kept, c)
			}
		}
		selected = kept
	}

	sideLookup := func(id object.ID) SymmetricSide {
		if !opts.TrackSides && opts.SideFilter == SideFilterNone {
			return SideNone
		}
		if def.Symmetric == nil {
			if opts.SideFilter == SideFilterRightOnly {
				return SideRight
			}
			return SideNone
		}
		if leftSide[id] {
			return SideLeft
		}
		return SideRight
	}

	if onCollectedGraph != nil {
		parentsOf := func(id object.ID) []object.Commit {
			if c, ok := tracker.commitsByID[id]; ok {
				if st := se.stateFor(c); st != nil {
					ps := st.parents
					if opts.FirstParent && len(ps) > 1 {
						ps = ps[:1]
					}
					return slices.Clone(ps)
				}
			}
			ps := tracker.rawParents[id]
			if opts.FirstParent && len(ps) > 1 {
				ps = ps[:1]
			}
			return slices.Clone(ps)
		}
		onCollectedGraph(slices.Clone(ordered), trueExcludedSet, parentsOf)
	}

	return emitFilteredSequenceWithMaps(
		ctx,
		def,
		effectiveOrder,
		tracker,
		se,
		selected,
		displayedParentsMap,
		originalParentsMap,
		sideLookup,
		patchEquivSet,
		msgFilter,
		fn,
	)
}

func sortByTopologyRank(
	vertices []object.Commit,
	se *simpEngine,
	firstParentOnly bool,
	inSet map[object.ID]struct{},
	rank map[object.ID]int,
) []object.Commit {
	indegree := make(map[object.ID]int, len(vertices))
	for _, c := range vertices {
		indegree[c.ID()] = 0
	}
	for _, c := range vertices {
		st := se.stateFor(c)
		limit := st.parents
		if firstParentOnly && len(limit) > 1 {
			limit = limit[:1]
		}
		for _, p := range limit {
			if _, ok := inSet[p.ID()]; ok {
				indegree[p.ID()]++
			}
		}
	}
	pq := newCommitPrioQueue(func(a, b object.Commit) int {
		return cmp.Compare(rank[a.ID()], rank[b.ID()])
	})
	for _, c := range vertices {
		if indegree[c.ID()] == 0 {
			pq.Put(c)
		}
	}
	out := make([]object.Commit, 0, len(vertices))
	for {
		cur, ok := pq.Get()
		if !ok {
			break
		}
		out = append(out, cur)
		st := se.stateFor(cur)
		limit := st.parents
		if firstParentOnly && len(limit) > 1 {
			limit = limit[:1]
		}
		for _, p := range limit {
			pid := p.ID()
			if _, ok := inSet[pid]; !ok {
				continue
			}
			indegree[pid]--
			if indegree[pid] == 0 {
				pq.Put(p)
			}
		}
	}
	return out
}

func sortInGitTopologicalOrder(
	orig []object.Commit,
	se *simpEngine,
	tracker *graphTracker,
	firstParentOnly bool,
	inSet map[object.ID]struct{},
	order WalkOrder,
) []object.Commit {
	if len(orig) == 0 {
		return nil
	}
	indegree := make(map[object.ID]int, len(orig))
	for _, c := range orig {
		indegree[c.ID()] = 1
	}
	for _, c := range orig {
		st := se.stateFor(c)
		limit := st.parents
		if firstParentOnly && len(limit) > 1 {
			limit = limit[:1]
		}
		for _, p := range limit {
			if _, ok := inSet[p.ID()]; ok && indegree[p.ID()] > 0 {
				indegree[p.ID()]++
			}
		}
	}

	var pq *commitPrioQueue
	switch order {
	case OrderDate:
		pq = newCommitPrioQueue(func(a, b object.Commit) int {
			return cmp.Compare(tracker.committerTime[b.ID()], tracker.committerTime[a.ID()])
		})
	case OrderAuthorDate:
		pq = newCommitPrioQueue(func(a, b object.Commit) int {
			return cmp.Compare(tracker.authorTime[b.ID()], tracker.authorTime[a.ID()])
		})
	default: // OrderTopological (graph order LIFO)
		pq = newCommitPrioQueue(nil)
	}

	for _, c := range orig {
		if indegree[c.ID()] == 1 {
			pq.Put(c)
		}
	}
	if order == OrderTopological {
		pq.Reverse()
	}

	out := make([]object.Commit, 0, len(orig))
	for {
		cur, ok := pq.Get()
		if !ok {
			break
		}
		st := se.stateFor(cur)
		limit := st.parents
		if firstParentOnly && len(limit) > 1 {
			limit = limit[:1]
		}
		for _, p := range limit {
			pid := p.ID()
			if indegree[pid] == 0 {
				continue
			}
			indegree[pid]--
			if indegree[pid] == 1 {
				pq.Put(p)
			}
		}
		indegree[cur.ID()] = 0
		out = append(out, cur)
	}
	return out
}

func computeNonMaximalInPositive(
	commits []object.Commit,
	se *simpEngine,
	firstParentOnly bool,
	posSet map[object.ID]struct{},
) map[object.ID]struct{} {
	nonMax := make(map[object.ID]struct{})
	var queue []object.Commit
	for _, c := range commits {
		st := se.stateFor(c)
		limit := st.parents
		if firstParentOnly && len(limit) > 1 {
			limit = limit[:1]
		}
		for _, p := range limit {
			if _, inPos := posSet[p.ID()]; !inPos {
				continue
			}
			if _, seen := nonMax[p.ID()]; !seen {
				nonMax[p.ID()] = struct{}{}
				queue = append(queue, p)
			}
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		st := se.stateFor(cur)
		limit := st.parents
		if firstParentOnly && len(limit) > 1 {
			limit = limit[:1]
		}
		for _, nxt := range limit {
			if _, inPos := posSet[nxt.ID()]; !inPos {
				continue
			}
			if _, seen := nonMax[nxt.ID()]; !seen {
				nonMax[nxt.ID()] = struct{}{}
				queue = append(queue, nxt)
			}
		}
	}
	return nonMax
}

func filterExactAncestryPath(
	ctx context.Context,
	ordered []object.Commit,
	opts WalkOptions,
	tracker *graphTracker,
	se *simpEngine,
	excludedTips map[object.ID]struct{},
) ([]object.Commit, error) {
	if len(ordered) == 0 {
		return nil, nil
	}
	anchorSet := make(map[object.ID]object.Commit)
	if len(opts.AncestryAnchors) > 0 {
		for _, a := range opts.AncestryAnchors {
			_, pres, err := tracker.expandCommitTopology(ctx, a, true, false, opts.FirstParent, true)
			if err != nil {
				return nil, err
			}
			if pres {
				anchorSet[a.ID()] = a
			}
		}
	} else {
		for id := range excludedTips {
			anchorSet[id] = tracker.commitsByID[id]
		}
	}
	if len(anchorSet) == 0 {
		return nil, nil
	}

	selSet := make(map[object.ID]struct{}, len(ordered))
	for _, c := range ordered {
		selSet[c.ID()] = struct{}{}
	}

	// 1. Descendants of any anchor through selected set (allowing anchor endpoint outside selSet).
	revAdj := make(map[object.ID][]object.ID, len(ordered))
	descKeep := make(map[object.ID]struct{})
	var revQueue []object.ID

	for _, c := range ordered {
		cid := c.ID()
		if _, isAnchor := anchorSet[cid]; isAnchor {
			descKeep[cid] = struct{}{}
			revQueue = append(revQueue, cid)
		}
		st := se.stateFor(c)
		limit := st.parents
		if opts.FirstParent && len(limit) > 1 {
			limit = limit[:1]
		}
		for _, p := range limit {
			pid := p.ID()
			if _, isAnchor := anchorSet[pid]; isAnchor {
				if _, seen := descKeep[cid]; !seen {
					descKeep[cid] = struct{}{}
					revQueue = append(revQueue, cid)
				}
			}
			if _, inSel := selSet[pid]; inSel {
				revAdj[pid] = append(revAdj[pid], cid)
			}
		}
	}
	for len(revQueue) > 0 {
		cur := revQueue[0]
		revQueue = revQueue[1:]
		for _, childID := range revAdj[cur] {
			if _, seen := descKeep[childID]; !seen {
				descKeep[childID] = struct{}{}
				revQueue = append(revQueue, childID)
			}
		}
	}

	// 2. Ancestors of any anchor through selected set (allowing anchor endpoint outside selSet).
	ancKeep := make(map[object.ID]struct{})
	var fwdQueue []object.Commit
	for aid, aCommit := range anchorSet {
		if _, inSel := selSet[aid]; inSel {
			if _, seen := ancKeep[aid]; !seen {
				ancKeep[aid] = struct{}{}
				fwdQueue = append(fwdQueue, aCommit)
			}
			continue
		}
		if aCommit == nil {
			continue
		}
		parents, pres, err := tracker.expandCommitTopology(ctx, aCommit, true, false, opts.FirstParent, true)
		if err != nil {
			return nil, err
		}
		if !pres {
			continue
		}
		for _, p := range parents {
			ok, err := tracker.probeCommitPresent(ctx, p, true, false)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if _, inSel := selSet[p.ID()]; inSel {
				if _, seen := ancKeep[p.ID()]; !seen {
					ancKeep[p.ID()] = struct{}{}
					fwdQueue = append(fwdQueue, p)
				}
			}
		}
	}
	for len(fwdQueue) > 0 {
		cur := fwdQueue[0]
		fwdQueue = fwdQueue[1:]
		st := se.stateFor(cur)
		limit := st.parents
		if opts.FirstParent && len(limit) > 1 {
			limit = limit[:1]
		}
		for _, p := range limit {
			if _, inSel := selSet[p.ID()]; !inSel {
				continue
			}
			if _, seen := ancKeep[p.ID()]; !seen {
				ancKeep[p.ID()] = struct{}{}
				fwdQueue = append(fwdQueue, p)
			}
		}
	}

	out := make([]object.Commit, 0, len(ordered))
	for _, c := range ordered {
		cid := c.ID()
		_, inDesc := descKeep[cid]
		_, inAnc := ancKeep[cid]
		if inDesc || inAnc {
			out = append(out, c)
		}
	}
	return out, nil
}

// computePatchEquivalentSet computes two-phase stable patch IDs for non-merge
// commits on each side of a symmetric walk.
func computePatchEquivalentSet(
	ctx context.Context,
	selected []object.Commit,
	leftSide map[object.ID]bool,
	tracker *graphTracker,
	selector diff.Selector,
) (map[object.ID]bool, error) {
	hasLeft := false
	hasRight := false
	for _, c := range selected {
		if leftSide[c.ID()] {
			hasLeft = true
		} else {
			hasRight = true
		}
	}
	if !hasLeft || !hasRight {
		return nil, nil
	}

	type patchRecord struct {
		commit   object.Commit
		diffs    []diff.TreeDifference
		headerID object.ID
		fullID   object.ID
		hasFull  bool
		left     bool
	}

	tOpts := diff.DefaultTreeWalkOptions()
	tOpts.Selector = selector

	leftByHdr := make(map[object.ID][]*patchRecord)
	rightByHdr := make(map[object.ID][]*patchRecord)

	for _, c := range selected {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, pres, err := tracker.loadRawParents(ctx, c, true, false)
		if err != nil {
			return nil, err
		}
		if !pres {
			continue
		}
		var visParents []object.Commit
		for _, p := range raw {
			ok, err := tracker.probeCommitPresent(ctx, p, true, false)
			if err != nil {
				return nil, err
			}
			if ok {
				visParents = append(visParents, p)
			}
		}
		if len(visParents) > 1 {
			continue
		}
		var pTree object.Tree
		if len(visParents) == 1 {
			pTree, err = visParents[0].Tree(ctx)
			if err != nil {
				return nil, object.AttachSourceErrorID(visParents[0].ID(), err)
			}
			if r := object.BoundReader(visParents[0]); r != nil && object.BoundReader(pTree) == nil {
				pTree, _ = object.BindReader(pTree, r).(object.Tree)
			}
		}
		cTree, err := c.Tree(ctx)
		if err != nil {
			return nil, object.AttachSourceErrorID(c.ID(), err)
		}
		if r := object.BoundReader(c); r != nil && object.BoundReader(cTree) == nil {
			cTree, _ = object.BindReader(cTree, r).(object.Tree)
		}
		diffs, err := diff.Trees(ctx, pTree, cTree, tOpts)
		if err != nil {
			return nil, err
		}
		hdrID, err := patch.ComputePatchHeaderID(ctx, c.Format(), diffs)
		if err != nil {
			return nil, err
		}
		isLeft := leftSide[c.ID()]
		rec := &patchRecord{
			commit:   c,
			diffs:    diffs,
			headerID: hdrID,
			left:     isLeft,
		}
		if isLeft {
			leftByHdr[hdrID] = append(leftByHdr[hdrID], rec)
		} else {
			rightByHdr[hdrID] = append(rightByHdr[hdrID], rec)
		}
	}

	resolveFull := func(r *patchRecord) (object.ID, error) {
		if r.hasFull {
			return r.fullID, nil
		}
		fid, err := patch.ComputePatchID(ctx, r.commit.Format(), r.diffs, nil)
		if err != nil {
			return object.ID{}, err
		}
		r.fullID = fid
		r.hasFull = true
		return fid, nil
	}

	equiv := make(map[object.ID]bool)
	for hdr, lGroup := range leftByHdr {
		rGroup := rightByHdr[hdr]
		if len(rGroup) == 0 {
			continue
		}
		lFullSet := make(map[object.ID]struct{}, len(lGroup))
		for _, lr := range lGroup {
			fid, err := resolveFull(lr)
			if err != nil {
				return nil, err
			}
			lFullSet[fid] = struct{}{}
		}
		rFullSet := make(map[object.ID]struct{}, len(rGroup))
		for _, rr := range rGroup {
			fid, err := resolveFull(rr)
			if err != nil {
				return nil, err
			}
			rFullSet[fid] = struct{}{}
			if _, match := lFullSet[fid]; match {
				equiv[rr.commit.ID()] = true
			}
		}
		for _, lr := range lGroup {
			if _, match := rFullSet[lr.fullID]; match {
				equiv[lr.commit.ID()] = true
			}
		}
	}
	return equiv, nil
}

func emitFilteredSequenceWithMaps(
	ctx context.Context,
	def WalkDefinition,
	effectiveOrder WalkOrder,
	tracker *graphTracker,
	se *simpEngine,
	selected []object.Commit,
	displayedParentsMap map[object.ID][]object.Commit,
	originalParentsMap map[object.ID][]object.Commit,
	sideLookup func(object.ID) SymmetricSide,
	patchEquivSet map[object.ID]bool,
	msgFilter *compiledMessageFilter,
	fn func(WalkEntry) error,
) (WalkReport, error) {
	opts := def.Options
	hasPred := hasSelectionPredicate(opts.Predicate)
	needTime := opts.MinTime.IsSet() || opts.MaxTime.IsSet()
	needParentBounds := opts.MinParents > 0 || opts.MaxParents.IsSet()

	var ft *followTracker
	if opts.Follow != nil {
		ft = newFollowTracker(*opts.Follow)
	}

	maxCount, hasMaxCount := opts.MaxCount.Get()
	var retained []WalkEntry
	if !(hasMaxCount && maxCount == 0) {
		skippedCount := 0
		for _, c := range selected {
			if hasMaxCount && len(retained) >= maxCount {
				break
			}
			if err := ctx.Err(); err != nil {
				return WalkReport{}, err
			}
			cid := c.ID()

			if needTime {
				cTime, pres, err := tracker.getCommitterTime(ctx, c, true, false)
				if err != nil {
					return WalkReport{}, err
				}
				if !pres || !checkCandidateTimeBounds(cTime, opts) {
					continue
				}
			}

			if needParentBounds {
				pCount, err := visibleOverlayParentCount(ctx, tracker, c, true)
				if err != nil {
					return WalkReport{}, err
				}
				if !checkParentCountBounds(pCount, opts) {
					continue
				}
			}

			if msgFilter != nil {
				matched, err := msgFilter.matchesCommit(ctx, c, nil)
				if err != nil {
					return WalkReport{}, err
				}
				if !matched {
					continue
				}
			}

			var dispParents, origParents []object.Commit
			if displayedParentsMap != nil {
				dispParents = slices.Clone(displayedParentsMap[cid])
			}
			if originalParentsMap != nil {
				origParents = slices.Clone(originalParentsMap[cid])
			} else if opts.Boundary || ft != nil {
				raw, pres, err := tracker.loadRawParents(ctx, c, true, false)
				if err != nil {
					return WalkReport{}, err
				}
				if pres {
					for _, p := range raw {
						ok, err := tracker.probeCommitPresent(ctx, p, true, false)
						if err != nil {
							return WalkReport{}, err
						}
						if ok {
							origParents = append(origParents, p)
						}
					}
					dispParents = slices.Clone(origParents)
				}
			}

			var followedPath, sourcePath string
			if ft != nil {
				shown, fPath, sPath, err := ft.stepCommit(ctx, c, origParents)
				if err != nil {
					return WalkReport{}, err
				}
				if !shown {
					continue
				}
				followedPath = fPath
				sourcePath = sPath
			}

			var side SymmetricSide
			if sideLookup != nil {
				side = sideLookup(cid)
			}
			isPatchEquiv := patchEquivSet != nil && patchEquivSet[cid]

			if hasPred {
				keep, err := opts.Predicate.SelectCommit(ctx, SelectionCandidate{
					Commit:          c,
					Parents:         slices.Clone(dispParents),
					Side:            side,
					PatchEquivalent: isPatchEquiv,
					FollowedPath:    followedPath,
				})
				if err != nil {
					return WalkReport{}, object.AttachSourceErrorID(cid, err)
				}
				if !keep {
					continue
				}
			}

			var isTreeSame bool
			if se != nil && se.prune {
				if st := se.stateFor(c); st != nil {
					isTreeSame = st.treesame
				}
			}

			entry := WalkEntry{
				Commit:           c,
				Parents:          dispParents,
				OriginalParents:  origParents,
				TreeSame:         isTreeSame,
				Side:             side,
				PatchEquivalent:  isPatchEquiv,
				FollowedPath:     followedPath,
				FollowSourcePath: sourcePath,
			}

			if opts.OldestCount.IsSet() {
				retained = append(retained, entry)
				continue
			}
			if skippedCount < opts.Skip {
				skippedCount++
				continue
			}
			retained = append(retained, entry)
		}
	}

	if oldestCount, ok := opts.OldestCount.Get(); ok {
		if oldestCount == 0 {
			retained = nil
		} else if len(retained) > oldestCount {
			retained = retained[len(retained)-oldestCount:]
		}
	}

	// Boundary collection.
	if opts.Boundary && len(retained) > 0 {
		useRewrittenParents := opts.RewriteParents && se != nil && se.prune
		boundaries, err := buildBoundaryEntries(ctx, retained, effectiveOrder, useRewrittenParents, tracker)
		if err != nil {
			return WalkReport{}, err
		}
		retained = append(retained, boundaries...)
	}

	if opts.Reverse {
		slices.Reverse(retained)
	}

	for _, entry := range retained {
		if err := ctx.Err(); err != nil {
			return WalkReport{}, err
		}
		if err := fn(entry); err != nil {
			return WalkReport{}, err
		}
	}

	return WalkReport{
		Shallow:      tracker.shallow,
		PromisedCuts: tracker.promisedCuts(),
	}, nil
}

// buildBoundaryEntries collects and orders boundary commits reachable from
// shownEntries' parents.
func buildBoundaryEntries(
	ctx context.Context,
	shownEntries []WalkEntry,
	effectiveOrder WalkOrder,
	useRewrittenParents bool,
	tracker *graphTracker,
) ([]WalkEntry, error) {
	shownSet := make(map[object.ID]struct{}, len(shownEntries))
	for _, e := range shownEntries {
		shownSet[e.Commit.ID()] = struct{}{}
	}

	childShown := make(map[object.ID]struct{})
	var firstEncounter []object.Commit
	for _, e := range shownEntries {
		parents := e.Parents
		if !useRewrittenParents && len(e.OriginalParents) > 0 {
			parents = e.OriginalParents
		}
		for _, p := range parents {
			pid := p.ID()
			if _, isShown := shownSet[pid]; isShown {
				continue
			}
			if _, seen := childShown[pid]; seen {
				continue
			}
			ok, err := tracker.probeCommitPresent(ctx, p, true, false)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			childShown[pid] = struct{}{}
			firstEncounter = append(firstEncounter, p)
		}
	}
	if len(firstEncounter) == 0 {
		return nil, nil
	}

	// Reverse first-encounter order (matching head-insertion list construction).
	revList := make([]object.Commit, len(firstEncounter))
	boundarySet := make(map[object.ID]struct{}, len(firstEncounter))
	for i, b := range firstEncounter {
		revList[len(firstEncounter)-1-i] = b
		boundarySet[b.ID()] = struct{}{}
	}

	// Ensure parent links of boundary commits are available for topological ordering among boundaries.
	boundaryParents := make(map[object.ID][]object.Commit, len(revList))
	for _, b := range revList {
		bid := b.ID()
		raw, pres, err := tracker.loadRawParents(ctx, b, true, false)
		if err != nil {
			return nil, err
		}
		if !pres {
			continue
		}
		for _, bp := range raw {
			if _, inB := boundarySet[bp.ID()]; inB {
				boundaryParents[bid] = append(boundaryParents[bid], bp)
			}
		}
		if effectiveOrder == OrderDate {
			if _, _, err := tracker.getCommitterTime(ctx, b, true, false); err != nil {
				return nil, err
			}
		} else if effectiveOrder == OrderAuthorDate {
			if _, _, err := tracker.getAuthorTime(ctx, b, true, false); err != nil {
				return nil, err
			}
		}
	}

	sortedBoundaries := sortBoundaryList(revList, boundaryParents, boundarySet, tracker, effectiveOrder)
	out := make([]WalkEntry, len(sortedBoundaries))
	for i, b := range sortedBoundaries {
		var dispP []object.Commit
		if useRewrittenParents {
			raw := tracker.rawParents[b.ID()]
			for _, p := range raw {
				if !tracker.isAbsentPromised(p.ID()) {
					dispP = append(dispP, p)
				}
			}
		}
		out[i] = WalkEntry{
			Commit:   b,
			Parents:  dispP,
			Boundary: true,
			Side:     SideNone,
		}
	}
	return out, nil
}

func sortBoundaryList(
	orig []object.Commit,
	boundaryParents map[object.ID][]object.Commit,
	boundarySet map[object.ID]struct{},
	tracker *graphTracker,
	effectiveOrder WalkOrder,
) []object.Commit {
	indegree := make(map[object.ID]int, len(orig))
	posRank := make(map[object.ID]int, len(orig))
	for i, c := range orig {
		indegree[c.ID()] = 1
		posRank[c.ID()] = i
	}
	for _, c := range orig {
		for _, p := range boundaryParents[c.ID()] {
			if _, ok := boundarySet[p.ID()]; ok && indegree[p.ID()] > 0 {
				indegree[p.ID()]++
			}
		}
	}

	var pq *commitPrioQueue
	switch effectiveOrder {
	case OrderDate:
		pq = newCommitPrioQueue(func(a, b object.Commit) int {
			return cmp.Compare(tracker.committerTime[b.ID()], tracker.committerTime[a.ID()])
		})
	case OrderAuthorDate:
		pq = newCommitPrioQueue(func(a, b object.Commit) int {
			return cmp.Compare(tracker.authorTime[b.ID()], tracker.authorTime[a.ID()])
		})
	case OrderTopologyOnly:
		pq = newCommitPrioQueue(func(a, b object.Commit) int {
			return cmp.Compare(posRank[a.ID()], posRank[b.ID()])
		})
	default: // OrderDefault and OrderTopological use graph order (LIFO after Reverse)
		pq = newCommitPrioQueue(nil)
	}

	for _, c := range orig {
		if indegree[c.ID()] == 1 {
			pq.Put(c)
		}
	}
	if pq.compare == nil {
		pq.Reverse()
	}

	out := make([]object.Commit, 0, len(orig))
	for {
		cur, ok := pq.Get()
		if !ok {
			break
		}
		for _, p := range boundaryParents[cur.ID()] {
			pid := p.ID()
			if indegree[pid] == 0 {
				continue
			}
			indegree[pid]--
			if indegree[pid] == 1 {
				pq.Put(p)
			}
		}
		indegree[cur.ID()] = 0
		out = append(out, cur)
	}
	return out
}
