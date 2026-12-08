package blame

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
)

// BoundaryKind classifies why attribution stopped passing at a history-cutoff
// boundary commit.
type BoundaryKind uint8

const (
	// BoundaryNone indicates that the range did not stop at a history-cutoff
	// boundary.
	BoundaryNone BoundaryKind = iota
	// BoundaryExcluded indicates that attribution stopped at an explicitly
	// excluded commit or its ancestor (including Start in reverse blame).
	BoundaryExcluded
	// BoundaryShallow indicates that attribution stopped at a shallow boundary
	// commit whose stored parents were truncated.
	BoundaryShallow
	// BoundarySince indicates that attribution stopped at a commit below the
	// committer-time Since cutoff (or an ancestor of such a cut commit).
	BoundarySince
)

// Valid reports whether k is a recognized [BoundaryKind].
func (k BoundaryKind) Valid() bool {
	return k <= BoundarySince
}

// String returns the human-readable name of k.
func (k BoundaryKind) String() string {
	switch k {
	case BoundaryNone:
		return "none"
	case BoundaryExcluded:
		return "excluded"
	case BoundaryShallow:
		return "shallow"
	case BoundarySince:
		return "since"
	default:
		return fmt.Sprintf("BoundaryKind(%d)", uint8(k))
	}
}

// PreviousOrigin records the first scapegoat commit and path against which an
// attributed origin's blob was compared before settling.
type PreviousOrigin struct {
	CommitID object.ID
	Path     string
}

// IsSet reports whether p carries a populated commit ID.
func (p PreviousOrigin) IsSet() bool {
	return p.CommitID.IsSet()
}

// Range is one attributed contiguous interval of selected final-file lines.
type Range struct {
	CommitID      object.ID
	Uncommitted   bool
	OrigPath      string
	OrigStart     int
	FinalStart    int
	LineCount     int
	GroupBoundary bool
	Root          bool
	Boundary      BoundaryKind
	Ignored       bool
	Unblamable    bool
	Previous      PreviousOrigin
}

// IsBoundary reports whether r stopped at a history-cutoff boundary
// (r.Boundary != [BoundaryNone]).
func (r Range) IsBoundary() bool {
	return r.Boundary != BoundaryNone
}

// UncommittedContent supplies synthetic in-memory file bytes (already inbound-
// normalized for repository comparison), optional file mode and base tree, and
// extra merge parents placed in front of Request.Start as an uncommitted
// origin.
type UncommittedContent struct {
	Bytes        []byte
	Mode         object.Mode
	BaseTree     object.Tree
	ExtraParents []object.Commit
	AllowNewPath bool
}

// Options configures line selection, comparison, movement/copy detection, and
// history bounds for [Open] and [Blame] using plain scalar option fields whose
// zero values select literal false/0 settings. Use [DefaultOptions] for
// standard defaults.
type Options struct {
	Ranges             []RangeSpec
	Algorithm          lines.Algorithm
	IndentHeuristic    bool
	IgnoreWhitespace   bool
	FollowRenames      bool
	DetectMoves        bool
	MoveScore          int
	CopyScope          CopyScope
	CopyScore          int
	FirstParent        bool
	Since              opt.Val[int64]
	IgnoreRevs         []object.ID
	IgnoredLineMatcher IgnoredLineMatcher
	RegexCompiler      regex.Compiler
	RegexLocale        regex.Locale
	Funcname           lines.FuncnameFinder
	Textconv           content.TextconvFunc
	AllowProgramExec   bool
	Binary             diff.BinaryResolver
	AllowPromisorFetch bool
}

// DefaultOptions returns [Options] populated with standard blame defaults:
// Myers diff with indent heuristic enabled, significant whitespace, whole-file
// rename following, move and copy detection off with thresholds 20 and 40, all
// parents, no Since cutoff, a nil IgnoredLineMatcher (selecting
// [DefaultIgnoredLineMatcher]), and C regex locale.
func DefaultOptions() Options {
	return Options{
		Algorithm:       lines.Myers(),
		IndentHeuristic: true,
		FollowRenames:   true,
		MoveScore:       DefaultMoveScore,
		CopyScore:       DefaultCopyScore,
		RegexLocale:     regex.LocaleC,
	}
}

// ValidateOptions checks standalone invariants of opts before path, commit, or
// cancellation checks.
func ValidateOptions(opts Options) error {
	_, err := validateOptionsWithFormat(opts)
	return err
}

func validateOptionsWithFormat(opts Options) (object.Format, error) {
	if !opts.CopyScope.Valid() {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "CopyScope",
			Value:  opts.CopyScope.String(),
			Reason: "unknown copy scope",
		}
	}
	if opts.MoveScore < 0 {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "MoveScore",
			Value:  fmt.Sprintf("%d", opts.MoveScore),
			Reason: "move score threshold must be non-negative",
		}
	}
	if opts.CopyScore < 0 {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "CopyScore",
			Value:  fmt.Sprintf("%d", opts.CopyScore),
			Reason: "copy score threshold must be non-negative",
		}
	}

	if fn, ok := opts.Algorithm.(lines.AlgorithmFunc); ok && fn == nil {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Algorithm",
			Reason: "nil AlgorithmFunc",
		}
	}
	if fn, ok := opts.Funcname.(lines.FuncnameFinderFunc); ok && fn == nil {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Funcname",
			Reason: "nil FuncnameFinderFunc",
		}
	}
	if fn, ok := opts.RegexCompiler.(regex.CompilerFunc); ok && fn == nil {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "RegexCompiler",
			Reason: "nil CompilerFunc",
		}
	}
	if fn, ok := opts.Binary.(diff.BinaryResolverFunc); ok && fn == nil {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "Binary",
			Reason: "nil BinaryResolverFunc",
		}
	}
	if fn, ok := opts.IgnoredLineMatcher.(IgnoredLineMatcherFunc); ok && fn == nil {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "IgnoredLineMatcher",
			Reason: "nil IgnoredLineMatcherFunc",
		}
	}

	needsCompiler := false
	for _, spec := range opts.Ranges {
		if err := ValidateRangeSpec(spec); err != nil {
			return object.FormatUnset, err
		}
		if spec.StartKind == AnchorRegex || spec.StartKind == AnchorFuncname || spec.EndKind == EndRegex {
			needsCompiler = true
		}
	}
	if needsCompiler && opts.RegexCompiler == nil {
		return object.FormatUnset, &InvalidOptionsError{
			Option: "RegexCompiler",
			Reason: "regex compiler is required for regex or funcname range selectors",
		}
	}

	var expectedFmt object.Format
	for i, id := range opts.IgnoreRevs {
		if err := validateOptionID(fmt.Sprintf("IgnoreRevs[%d]", i), id, &expectedFmt); err != nil {
			return object.FormatUnset, err
		}
	}
	return expectedFmt, nil
}

func validateOptionID(optionName string, id object.ID, expectedFmt *object.Format) error {
	if !id.IsSet() || id.IsNull() {
		return &InvalidOptionsError{
			Option: optionName,
			Value:  id.String(),
			Reason: "unset or null object ID",
			Cause:  &object.InvalidLookupArgumentError{ID: id},
		}
	}
	idFmt := id.Format()
	if !idFmt.Valid() {
		return &InvalidOptionsError{
			Option: optionName,
			Value:  idFmt.String(),
			Reason: "invalid object ID hash format",
			Cause:  &object.InvalidIDError{Format: idFmt},
		}
	}
	if expectedFmt != nil {
		if !expectedFmt.Valid() {
			*expectedFmt = idFmt
		} else if idFmt != *expectedFmt {
			return &InvalidOptionsError{
				Option: optionName,
				Value:  id.String(),
				Reason: "object ID hash format mismatch",
				Cause:  &object.FormatMismatchError{Expected: *expectedFmt, Actual: idFmt, ID: id},
			}
		}
	}
	return nil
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
				Reason: "commit format does not match expected repository format",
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

func validateTreeOperand(optionName string, tr object.Tree, expectedFmt *object.Format) error {
	tFmt := tr.Format()
	id := tr.ID()
	if !tFmt.Valid() {
		return &InvalidOptionsError{
			Option: optionName,
			Value:  tFmt.String(),
			Reason: "invalid tree hash format",
			Cause:  &object.InvalidIDError{Format: tFmt},
		}
	}
	if id.IsSet() && id.Format() != tFmt {
		return &InvalidOptionsError{
			Option: optionName,
			Value:  id.String(),
			Reason: "tree ID format does not match tree format",
			Cause:  &object.FormatMismatchError{Expected: tFmt, Actual: id.Format(), ID: id},
		}
	}
	if expectedFmt != nil {
		if !expectedFmt.Valid() {
			*expectedFmt = tFmt
		} else if tFmt != *expectedFmt {
			return &InvalidOptionsError{
				Option: optionName,
				Value:  id.String(),
				Reason: "tree format does not match expected repository format",
				Cause:  &object.FormatMismatchError{Expected: *expectedFmt, Actual: tFmt, ID: id},
			}
		}
	}
	if !id.IsSet() || id.IsNull() {
		return &InvalidOptionsError{
			Option: optionName,
			Value:  id.String(),
			Reason: "unset or null tree ID",
			Cause:  &object.InvalidLookupArgumentError{ID: id},
		}
	}
	if k := tr.Kind(); k != object.KindTree {
		return &InvalidOptionsError{
			Option: optionName,
			Value:  k.String(),
			Reason: "supplied object is not a tree",
			Cause:  &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindTree, Actual: k},
		}
	}
	return nil
}

// Request bundles the target commits, exclusions, tree path, optional synthetic
// uncommitted content, and [Options] for a blame operation.
type Request struct {
	Start       object.Commit
	ReverseEnd  object.Commit
	Excludes    []object.Commit
	Path        string
	Uncommitted *UncommittedContent
	Options     Options
}

// Report summarizes shallow-boundary, absent-promised-commit, and starting-file
// content and line diagnostics of a blame operation.
type Report struct {
	Shallow             bool
	PromisedCuts        []revision.PromisedCut
	Content             []byte
	IncompleteFinalLine bool
	TotalLines          int
}

// Result holds the final-line-sorted, coalesced attribution ranges and [Report]
// of a completed [Blame] invocation.
type Result struct {
	Ranges []Range
	Report Report
}

type commitKey struct {
	uncommitted bool
	id          object.ID
}

func keyForOrigin(o *originSuspect) commitKey {
	if o.uncommitted {
		return commitKey{uncommitted: true}
	}
	return commitKey{id: o.commit.ID()}
}

type originSuspect struct {
	orderID     uint64
	uncommitted bool
	commit      object.Commit
	virtualTree object.Tree
	virtuals    []object.Commit
	path        string
	blobID      object.ID
	mode        object.Mode
	inlineBlob  object.Object
	data        []byte
	dataLoaded  bool
	lineSlices  [][]byte
	suspects    []*lineSuspect
	previous    *originSuspect
	guilty      bool
	pinned      int
	parentState uint8 // 0 = unknown, 1 = root (0 effective parents), 2 = non-root
}

func (o *originSuspect) dropBlob() {
	if o == nil {
		return
	}
	if !o.uncommitted {
		o.data = nil
		o.dataLoaded = false
	}
	o.lineSlices = nil
}

type lineSuspect struct {
	lno        int
	sLno       int
	numLines   int
	suspect    *originSuspect
	score      int
	scored     bool
	ignored    bool
	unblamable bool
}

type diffHunk struct {
	startA int
	countA int
	startB int
	countB int
}

type queuedCommit struct {
	key           commitKey
	commit        object.Commit
	committerTime int64
	seq           uint64
}

type commitPriorityQueue struct {
	items   []queuedCommit
	reverse bool
	nextSeq uint64
}

func (q *commitPriorityQueue) less(i, j int) bool {
	a, b := q.items[i], q.items[j]
	if a.key.uncommitted != b.key.uncommitted {
		return a.key.uncommitted
	}
	if a.committerTime != b.committerTime {
		if q.reverse {
			return a.committerTime < b.committerTime
		}
		return a.committerTime > b.committerTime
	}
	return a.seq < b.seq
}

func (q *commitPriorityQueue) siftUp(j int) {
	for {
		i := (j - 1) / 2
		if i == j || !q.less(j, i) {
			break
		}
		q.items[i], q.items[j] = q.items[j], q.items[i]
		j = i
	}
}

func (q *commitPriorityQueue) siftDown(i0, n int) {
	i := i0
	for {
		j1 := 2*i + 1
		if j1 >= n || j1 < 0 {
			break
		}
		j := j1
		if j2 := j1 + 1; j2 < n && q.less(j2, j1) {
			j = j2
		}
		if !q.less(j, i) {
			break
		}
		q.items[i], q.items[j] = q.items[j], q.items[i]
		i = j
	}
}

func (q *commitPriorityQueue) pushCommit(key commitKey, commit object.Commit, committerTime int64) {
	seq := q.nextSeq
	q.nextSeq++
	q.items = append(q.items, queuedCommit{
		key:           key,
		commit:        commit,
		committerTime: committerTime,
		seq:           seq,
	})
	q.siftUp(len(q.items) - 1)
}

func (q *commitPriorityQueue) popCommit() (queuedCommit, bool) {
	n := len(q.items)
	if n == 0 {
		return queuedCommit{}, false
	}
	n--
	item := q.items[0]
	q.items[0] = q.items[n]
	q.items[n] = queuedCommit{}
	q.items = q.items[:n]
	if n > 1 {
		q.siftDown(0, n)
	}
	return item, true
}

// Stream incrementally computes and yields attributed [Range] values in native
// resolution order.
type Stream struct {
	objs           object.Reader
	format         object.Format
	opts           Options
	detectMoves    bool
	reverse        bool
	startID        object.ID
	reverseGraph   reverseChildGraph
	gt             *revision.GraphTracker
	excludedAncs   *revision.AncestorSet
	sinceCutAncs   *revision.AncestorSet
	directExcluded map[object.ID]struct{}
	directSinceCut map[object.ID]struct{}
	shallowSet     map[object.ID]struct{}
	ignoreSet      map[object.ID]struct{}
	committerTimes map[object.ID]int64

	finalBuf            []byte
	lineStarts          []int
	totalLines          int
	incompleteFinalLine bool

	nextOriginOrder uint64
	originsByCommit map[commitKey][]*originSuspect
	queue           *commitPriorityQueue
	hasActiveCommit bool
	activeCommit    queuedCommit
	pendingRanges   []Range

	done           bool
	terminalErr    error
	snapshotSaved  bool
	snapshotReport Report
	closed         bool
}

// Open validates req, reads the starting blob (or synthetic uncommitted
// content), resolves requested line ranges, and initializes an incremental
// blame [*Stream].
func Open(ctx context.Context, objs object.Reader, req Request) (*Stream, error) {
	assertContext(ctx)

	optFmt, err := validateOptionsWithFormat(req.Options)
	if err != nil {
		return nil, err
	}

	if objs == nil {
		return nil, &InvalidOptionsError{
			Option: "Objects",
			Reason: "nil object.Reader",
			Cause:  &object.InvalidLookupArgumentError{},
		}
	}

	var expectedFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format() != object.FormatUnset {
		expectedFmt = f.Format()
		if !expectedFmt.Valid() {
			return nil, &InvalidOptionsError{
				Option: "Objects",
				Value:  expectedFmt.String(),
				Reason: "invalid object store hash format",
				Cause:  &object.InvalidIDError{Format: expectedFmt},
			}
		}
	}
	if optFmt.Valid() {
		if !expectedFmt.Valid() {
			expectedFmt = optFmt
		} else if optFmt != expectedFmt {
			return nil, &InvalidOptionsError{
				Option: "Options",
				Value:  optFmt.String(),
				Reason: "option object ID format does not match object store format",
				Cause:  &object.FormatMismatchError{Expected: expectedFmt, Actual: optFmt},
			}
		}
	}

	if err := diff.ValidateTreePath(req.Path, false); err != nil {
		return nil, err
	}

	if err := validateCommitOperand("Start", req.Start, &expectedFmt); err != nil {
		return nil, err
	}
	if req.ReverseEnd != nil {
		if err := validateCommitOperand("ReverseEnd", req.ReverseEnd, &expectedFmt); err != nil {
			return nil, err
		}
		if req.Uncommitted != nil {
			return nil, &InvalidOptionsError{
				Option: "Uncommitted",
				Reason: "uncommitted content cannot be combined with reverse blame",
			}
		}
		if len(req.Excludes) > 0 {
			return nil, &InvalidOptionsError{
				Option: "Excludes",
				Reason: "explicit exclusions cannot be combined with reverse blame",
			}
		}
		if req.Options.FirstParent && req.Start.ID() == req.ReverseEnd.ID() {
			return nil, &InvalidOptionsError{
				Option: "ReverseEnd",
				Value:  req.ReverseEnd.ID().String(),
				Reason: "reverse first-parent blame requires ReverseEnd distinct from Start",
			}
		}
	}
	for i, ex := range req.Excludes {
		if err := validateCommitOperand(fmt.Sprintf("Excludes[%d]", i), ex, &expectedFmt); err != nil {
			return nil, err
		}
	}
	if req.Uncommitted != nil {
		if req.Uncommitted.Mode != 0 {
			im, ok := diff.InterpretedMode(req.Uncommitted.Mode)
			if !ok || (im != object.ModeRegular && im != object.ModeExecutable && im != object.ModeSymlink) {
				return nil, &InvalidOptionsError{
					Option: "Uncommitted.Mode",
					Value:  fmt.Sprintf("%o", req.Uncommitted.Mode),
					Reason: "uncommitted mode must be regular, executable, or symlink",
				}
			}
		}
		if req.Uncommitted.BaseTree != nil {
			if err := validateTreeOperand("Uncommitted.BaseTree", req.Uncommitted.BaseTree, &expectedFmt); err != nil {
				return nil, err
			}
		}
		for i, ep := range req.Uncommitted.ExtraParents {
			if err := validateCommitOperand(fmt.Sprintf("Uncommitted.ExtraParents[%d]", i), ep, &expectedFmt); err != nil {
				return nil, err
			}
		}
	}
	if optFmt.Valid() && expectedFmt.Valid() && optFmt != expectedFmt {
		return nil, &InvalidOptionsError{
			Option: "Options",
			Value:  optFmt.String(),
			Reason: "option object ID format does not match commit format",
			Cause:  &object.FormatMismatchError{Expected: expectedFmt, Actual: optFmt},
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	opCtx := ctx
	if !req.Options.AllowPromisorFetch {
		opCtx = promisor.WithoutFetch(ctx)
	}
	opCtx = shallow.WithQueryCache(opCtx)

	effectiveReader := objs
	rawShallows, err := shallow.ResolveBoundary(opCtx, expectedFmt, nil, effectiveReader)
	if err != nil {
		return nil, err
	}
	var shallowSet map[object.ID]struct{}
	if len(rawShallows) > 0 {
		shallowSet = make(map[object.ID]struct{}, len(rawShallows))
		for _, sid := range rawShallows {
			overridden, oErr := shallow.HasParentOverride(opCtx, effectiveReader, sid)
			if oErr != nil {
				return nil, oErr
			}
			if !overridden {
				shallowSet[sid] = struct{}{}
			}
		}
	}

	gt := revision.NewGraphTracker()
	startCommit, err := bindAndVerifyCommit(opCtx, effectiveReader, req.Start, gt)
	if err != nil {
		return nil, err
	}

	var reverseEndCommit object.Commit
	if req.ReverseEnd != nil {
		reverseEndCommit, err = bindAndVerifyCommit(opCtx, effectiveReader, req.ReverseEnd, gt)
		if err != nil {
			return nil, err
		}
	}

	var extraParents []object.Commit
	if req.Uncommitted != nil && len(req.Uncommitted.ExtraParents) > 0 {
		extraParents = make([]object.Commit, len(req.Uncommitted.ExtraParents))
		for i, ep := range req.Uncommitted.ExtraParents {
			boundEP, err := bindAndVerifyCommit(opCtx, effectiveReader, ep, gt)
			if err != nil {
				return nil, err
			}
			extraParents[i] = boundEP
		}
	}

	var (
		directExcluded map[object.ID]struct{}
		excludedAncs   *revision.AncestorSet
	)
	if len(req.Excludes) > 0 {
		directExcluded, excludedAncs, err = prepareExcludedAncestry(opCtx, effectiveReader, req.Excludes, gt)
		if err != nil {
			return nil, err
		}
	}

	var revGraph reverseChildGraph
	if reverseEndCommit != nil {
		revGraph, err = buildReverseChildGraph(
			opCtx,
			startCommit,
			reverseEndCommit,
			req.Options.FirstParent,
			req.Options.Since.IsSet(),
			req.Options.Since.ValueOrZero(),
			gt,
		)
		if err != nil {
			return nil, err
		}
	}

	var ignoreSet map[object.ID]struct{}
	if len(req.Options.IgnoreRevs) > 0 {
		ignoreSet = make(map[object.ID]struct{}, len(req.Options.IgnoreRevs))
		for _, id := range req.Options.IgnoreRevs {
			ignoreSet[id] = struct{}{}
		}
	}

	s := &Stream{
		objs:            effectiveReader,
		format:          expectedFmt,
		opts:            cloneOptions(req.Options),
		detectMoves:     req.Options.DetectMoves || req.Options.CopyScope != CopyNone,
		reverse:         reverseEndCommit != nil,
		startID:         startCommit.ID(),
		reverseGraph:    revGraph,
		gt:              gt,
		excludedAncs:    excludedAncs,
		sinceCutAncs:    gt.NewAncestorSet(true),
		directExcluded:  directExcluded,
		directSinceCut:  revGraph.sinceCutSet,
		shallowSet:      shallowSet,
		ignoreSet:       ignoreSet,
		committerTimes:  make(map[object.ID]int64),
		originsByCommit: make(map[commitKey][]*originSuspect),
		queue: &commitPriorityQueue{
			reverse: reverseEndCommit != nil,
		},
	}

	var initialOrigin *originSuspect
	if req.Uncommitted != nil {
		initialOrigin, err = s.prepareUncommittedOrigin(opCtx, startCommit, extraParents, req.Path, *req.Uncommitted)
		if err != nil {
			return nil, err
		}
	} else {
		initialOrigin, err = s.prepareCommitOrigin(opCtx, startCommit, req.Path)
		if err != nil {
			return nil, err
		}
	}

	s.finalBuf = initialOrigin.data
	fileLines := lines.SplitLines(s.finalBuf)
	s.totalLines = len(fileLines)
	s.incompleteFinalLine = s.totalLines > 0 && !fileLines[s.totalLines-1].HasFinalLF()
	s.lineStarts = computeLineStartsFromLines(fileLines, len(s.finalBuf))

	resolvedRanges, err := ResolveRanges(opCtx, s.finalBuf, s.opts.Ranges, RangeResolveOptions{
		Compiler: s.opts.RegexCompiler,
		Locale:   s.opts.RegexLocale,
		Funcname: s.opts.Funcname,
	})
	if err != nil {
		return nil, err
	}

	suspects := make([]*lineSuspect, len(resolvedRanges))
	for i, r := range resolvedRanges {
		suspects[i] = &lineSuspect{
			lno:      r.Start,
			sLno:     r.Start,
			numLines: r.Count(),
			suspect:  initialOrigin,
		}
	}
	initialOrigin.suspects = suspects

	if len(suspects) > 0 {
		if err := s.enqueueOriginCommit(opCtx, initialOrigin); err != nil {
			return nil, err
		}
	} else {
		s.finishComplete()
	}

	return s, nil
}

func cloneOptions(opts Options) Options {
	opts.Ranges = slices.Clone(opts.Ranges)
	opts.IgnoreRevs = slices.Clone(opts.IgnoreRevs)
	return opts
}

func bindAndVerifyCommit(
	ctx context.Context,
	objs object.Reader,
	commit object.Commit,
	gt *revision.GraphTracker,
) (object.Commit, error) {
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
		if b, bOK := object.BindReader(bound, objs).(object.Commit); bOK {
			bound = b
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
		return bound, nil
	}
	return nil, object.AttachSourceErrorID(cid, err)
}

func prepareExcludedAncestry(
	ctx context.Context,
	objs object.Reader,
	excludes []object.Commit,
	gt *revision.GraphTracker,
) (map[object.ID]struct{}, *revision.AncestorSet, error) {
	direct := make(map[object.ID]struct{}, len(excludes))
	seenSeed := make(map[object.ID]struct{}, len(excludes))
	seeds := make([]object.Commit, 0, len(excludes))

	for _, ex := range excludes {
		id := ex.ID()
		obj, err := objs.Object(ctx, id)
		if err != nil {
			if errors.Is(err, promisor.ErrPromised) {
				lazyEx, lErr := revision.LazyCommit(id, objs)
				if lErr != nil {
					return nil, nil, lErr
				}
				if _, pErr := gt.ProbePresent(ctx, lazyEx, false, true); pErr != nil {
					return nil, nil, pErr
				}
				direct[id] = struct{}{}
				continue
			}
			if errors.Is(err, object.ErrNotFound) && object.HasInMemoryPayload(ex) {
				bound, ok := object.BindReader(ex, objs).(object.Commit)
				if !ok {
					bound = ex
				}
				direct[id] = struct{}{}
				if _, exists := seenSeed[id]; !exists {
					seenSeed[id] = struct{}{}
					seeds = append(seeds, bound)
				}
				continue
			}
			return nil, nil, object.AttachSourceErrorID(id, err)
		}
		if obj.Kind() != object.KindCommit {
			return nil, nil, &object.UnexpectedObjectTypeError{
				ID:       id,
				Expected: object.KindCommit,
				Actual:   obj.Kind(),
			}
		}
		bound, ok := obj.(object.Commit)
		if !ok {
			lazyObj, lErr := object.NewLazyObject(id, object.KindCommit, obj, objs)
			if lErr != nil {
				return nil, nil, lErr
			}
			bound = lazyObj.(object.Commit)
		}
		if b, bOK := object.BindReader(bound, objs).(object.Commit); bOK {
			bound = b
		}
		if err := gt.InspectCommits(ctx, bound); err != nil {
			return nil, nil, err
		}
		direct[id] = struct{}{}
		if _, exists := seenSeed[id]; !exists {
			seenSeed[id] = struct{}{}
			seeds = append(seeds, bound)
		}
	}

	ancs := gt.NewAncestorSet(true)
	if err := ancs.Add(ctx, seeds...); err != nil {
		return nil, nil, err
	}
	return direct, ancs, nil
}

type resolvedTreeEntry struct {
	blobID     object.ID
	mode       object.Mode
	inlineBlob object.Object
	observed   ObservedPathKind
	found      bool
}

func inlineEntryObject(entry object.Entry) object.Object {
	if entry == nil {
		return nil
	}
	if obj, ok := entry.Object(); ok && obj != nil && object.HasInMemoryPayload(obj) {
		return obj
	}
	return nil
}

func inspectCommitPath(
	ctx context.Context,
	objs object.Reader,
	commit object.Commit,
	path string,
) (resolvedTreeEntry, error) {
	root, err := commit.Tree(ctx)
	if err != nil {
		return resolvedTreeEntry{}, object.AttachSourceErrorID(commit.ID(), err)
	}
	return inspectTreePath(ctx, objs, root, path, true)
}

func inspectTreePath(
	ctx context.Context,
	objs object.Reader,
	root object.Tree,
	path string,
	verifyLeafBlob bool,
) (resolvedTreeEntry, error) {
	if root == nil {
		return resolvedTreeEntry{observed: ObservedAbsent}, nil
	}
	if bound, ok := object.BindReader(root, objs).(object.Tree); ok {
		root = bound
	}

	components := strings.Split(path, "/")
	cur := root
	for i, comp := range components {
		entry, err := cur.Entry(ctx, comp)
		if err != nil {
			if errors.Is(err, object.ErrMissingField) {
				return resolvedTreeEntry{observed: ObservedAbsent}, nil
			}
			return resolvedTreeEntry{}, object.AttachSourceErrorID(cur.ID(), err)
		}
		mode := entry.Mode()
		if i+1 < len(components) {
			if mode == object.ModeGitlink {
				return resolvedTreeEntry{
					mode:     mode,
					observed: ObservedSubmodule,
				}, nil
			}
			if mode != object.ModeDir {
				return resolvedTreeEntry{observed: ObservedAbsent}, nil
			}
			subObj, ok := entry.Object()
			if !ok || subObj == nil {
				subObj, err = objs.Object(ctx, entry.TargetID())
				if err != nil {
					return resolvedTreeEntry{}, object.AttachSourceErrorID(entry.TargetID(), err)
				}
			}
			if subObj.Kind() != object.KindTree {
				return resolvedTreeEntry{}, &object.UnexpectedObjectTypeError{
					ID:       entry.TargetID(),
					Expected: object.KindTree,
					Actual:   subObj.Kind(),
				}
			}
			nextTree, ok := subObj.(object.Tree)
			if !ok {
				lazyTree, lErr := object.NewLazyObject(entry.TargetID(), object.KindTree, subObj, objs)
				if lErr != nil {
					return resolvedTreeEntry{}, lErr
				}
				nextTree = lazyTree.(object.Tree)
			}
			if bound, bOK := object.BindReader(nextTree, objs).(object.Tree); bOK {
				nextTree = bound
			}
			cur = nextTree
			continue
		}

		switch mode {
		case object.ModeDir:
			return resolvedTreeEntry{
				blobID:   entry.TargetID(),
				mode:     mode,
				observed: ObservedDirectory,
			}, nil
		case object.ModeGitlink:
			return resolvedTreeEntry{
				blobID:   entry.TargetID(),
				mode:     mode,
				observed: ObservedSubmodule,
			}, nil
		}

		inlineObj := inlineEntryObject(entry)
		if !verifyLeafBlob {
			if inlineObj != nil && inlineObj.Kind() != object.KindBlob {
				return resolvedTreeEntry{
					blobID:   entry.TargetID(),
					mode:     mode,
					observed: ObservedUnexpectedObject,
				}, nil
			}
			return resolvedTreeEntry{
				blobID:     entry.TargetID(),
				mode:       mode,
				inlineBlob: inlineObj,
				found:      true,
			}, nil
		}

		targetObj, err := objs.Object(ctx, entry.TargetID())
		if err != nil {
			if !errors.Is(err, promisor.ErrPromised) && errors.Is(err, object.ErrNotFound) && inlineObj != nil {
				targetObj = inlineObj
				err = nil
			}
			if err != nil {
				return resolvedTreeEntry{}, object.AttachSourceErrorID(entry.TargetID(), err)
			}
		}
		if targetObj.Kind() != object.KindBlob {
			return resolvedTreeEntry{
				blobID:   entry.TargetID(),
				mode:     mode,
				observed: ObservedUnexpectedObject,
			}, nil
		}
		return resolvedTreeEntry{
			blobID:     entry.TargetID(),
			mode:       mode,
			inlineBlob: inlineObj,
			found:      true,
		}, nil
	}
	return resolvedTreeEntry{observed: ObservedAbsent}, nil
}

func (s *Stream) prepareCommitOrigin(
	ctx context.Context,
	startCommit object.Commit,
	path string,
) (*originSuspect, error) {
	resolved, err := inspectCommitPath(ctx, s.objs, startCommit, path)
	if err != nil {
		return nil, err
	}
	if !resolved.found {
		return nil, &PathUnavailableError{
			CommitID: startCommit.ID(),
			Path:     path,
			Observed: resolved.observed,
			Mode:     resolved.mode,
		}
	}

	o := s.getOrigin(startCommit, path)
	o.blobID = resolved.blobID
	o.mode = resolved.mode
	o.inlineBlob = resolved.inlineBlob
	if _, err := s.loadOriginBytes(ctx, o, false); err != nil {
		return nil, err
	}
	return o, nil
}

func (s *Stream) prepareUncommittedOrigin(
	ctx context.Context,
	startCommit object.Commit,
	extraParents []object.Commit,
	path string,
	uncommitted UncommittedContent,
) (*originSuspect, error) {
	allParents := make([]object.Commit, 0, 1+len(extraParents))
	allParents = append(allParents, startCommit)
	allParents = append(allParents, extraParents...)

	var (
		verified  bool
		foundMode object.Mode
		startObs  resolvedTreeEntry
	)
	for i, p := range allParents {
		res, err := inspectCommitPath(ctx, s.objs, p, path)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			startObs = res
		}
		if res.found && !verified {
			verified = true
			foundMode = res.mode
			break
		}
	}

	var boundBaseTree object.Tree
	if uncommitted.BaseTree != nil {
		boundBaseTree = uncommitted.BaseTree
		if b, ok := object.BindReader(boundBaseTree, s.objs).(object.Tree); ok {
			boundBaseTree = b
		}
	}

	if !verified && boundBaseTree != nil {
		baseRes, err := inspectTreePath(ctx, s.objs, boundBaseTree, path, false)
		if err != nil {
			return nil, err
		}
		if baseRes.found {
			verified = true
			foundMode = baseRes.mode
		} else if startObs.observed == ObservedAbsent && baseRes.observed != ObservedAbsent {
			startObs = baseRes
		}
	}

	if !verified && !uncommitted.AllowNewPath {
		return nil, &PathUnavailableError{
			CommitID: startCommit.ID(),
			Path:     path,
			Observed: startObs.observed,
			Mode:     startObs.mode,
		}
	}
	if uncommitted.Mode != 0 {
		foundMode, _ = diff.InterpretedMode(uncommitted.Mode)
	} else if !verified {
		foundMode = object.ModeRegular
	} else if im, ok := diff.InterpretedMode(foundMode); ok {
		foundMode = im
	}

	rawData := slices.Clone(uncommitted.Bytes)
	rawBlobObj, err := object.NewBlob(ctx, s.format, object.NewBytesContent(rawData))
	if err != nil {
		return nil, err
	}

	displayData := rawData
	if s.opts.Textconv != nil && foundMode != object.ModeSymlink {
		converted, err := s.opts.Textconv(ctx, content.TextconvInput{
			Path:             path,
			SideID:           object.ID{},
			Content:          rawData,
			AllowProgramExec: s.opts.AllowProgramExec,
		})
		if err != nil {
			if isContextErr(ctx, err) {
				return nil, ctx.Err()
			}
			return nil, err
		}
		displayData = converted
	}

	baseTree := boundBaseTree
	if baseTree == nil {
		startTree, err := startCommit.Tree(ctx)
		if err != nil {
			return nil, object.AttachSourceErrorID(startCommit.ID(), err)
		}
		if startTree != nil {
			if bound, ok := object.BindReader(startTree, s.objs).(object.Tree); ok {
				startTree = bound
			}
		}
		baseTree = startTree
	}

	edit, err := object.NewTreeEdit(path, foundMode, rawBlobObj)
	if err != nil {
		return nil, err
	}
	virtualTree, err := object.ModifyTree(ctx, s.format, baseTree, edit)
	if err != nil {
		return nil, err
	}
	if bound, ok := object.BindReader(virtualTree, s.objs).(object.Tree); ok {
		virtualTree = bound
	}

	scapegoats := allParents
	if s.opts.FirstParent && len(scapegoats) > 1 {
		scapegoats = scapegoats[:1]
	}

	s.nextOriginOrder++
	o := &originSuspect{
		orderID:     s.nextOriginOrder,
		uncommitted: true,
		virtualTree: virtualTree,
		virtuals:    scapegoats,
		path:        path,
		blobID:      rawBlobObj.ID(),
		mode:        foundMode,
		data:        displayData,
		dataLoaded:  true,
	}
	key := commitKey{uncommitted: true}
	s.originsByCommit[key] = []*originSuspect{o}
	return o, nil
}

// Report returns the current shallow, promised-cut, starting-content, total-line,
// and incomplete-final-line diagnostics of s. Calling Report after
// [Stream.Close] panics as misuse.
func (s *Stream) Report() Report {
	if s == nil {
		panic(panicNilStream)
	}
	if s.closed {
		panic(panicClosedStream)
	}
	if s.snapshotSaved {
		return Report{
			Shallow:             s.snapshotReport.Shallow,
			PromisedCuts:        slices.Clone(s.snapshotReport.PromisedCuts),
			Content:             slices.Clone(s.snapshotReport.Content),
			IncompleteFinalLine: s.snapshotReport.IncompleteFinalLine,
			TotalLines:          s.snapshotReport.TotalLines,
		}
	}
	return s.computeLiveReport()
}

func (s *Stream) computeLiveReport() Report {
	shallowFlag := len(s.shallowSet) > 0 || s.reverseGraph.shallow
	var cuts []revision.PromisedCut
	if s.gt != nil {
		if s.gt.Shallow() {
			shallowFlag = true
		}
		cuts = mergePromisedCuts(s.gt.PromisedCuts(), s.reverseGraph.promisedCuts)
	} else if len(s.reverseGraph.promisedCuts) > 0 {
		cuts = slices.Clone(s.reverseGraph.promisedCuts)
	}
	return Report{
		Shallow:             shallowFlag,
		PromisedCuts:        cuts,
		Content:             slices.Clone(s.finalBuf),
		IncompleteFinalLine: s.incompleteFinalLine,
		TotalLines:          s.totalLines,
	}
}

func mergePromisedCuts(a, b []revision.PromisedCut) []revision.PromisedCut {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	byID := make(map[object.ID]revision.PromisedCut, len(a)+len(b))
	for _, c := range a {
		prev := byID[c.ID]
		prev.ID = c.ID
		prev.Started = prev.Started || c.Started
		prev.Excluded = prev.Excluded || c.Excluded
		byID[c.ID] = prev
	}
	for _, c := range b {
		prev := byID[c.ID]
		prev.ID = c.ID
		prev.Started = prev.Started || c.Started
		prev.Excluded = prev.Excluded || c.Excluded
		byID[c.ID] = prev
	}
	ids := make([]object.ID, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	out := make([]revision.PromisedCut, len(ids))
	for i, id := range ids {
		out[i] = byID[id]
	}
	return out
}

// Close releases internal buffers and pending state owned by s. Close is
// idempotent; calling [Stream.Next] or [Stream.Report] after Close panics.
func (s *Stream) Close() error {
	if s == nil {
		panic(panicNilStream)
	}
	if s.closed {
		return nil
	}
	s.clearInternalState()
	s.snapshotReport = Report{}
	s.snapshotSaved = false
	s.pendingRanges = nil
	s.closed = true
	return nil
}

func (s *Stream) snapshotAndRelease() {
	if !s.snapshotSaved {
		s.snapshotReport = s.computeLiveReport()
		s.snapshotSaved = true
	}
	s.clearInternalState()
}

func (s *Stream) clearInternalState() {
	s.finalBuf = nil
	s.lineStarts = nil
	s.originsByCommit = nil
	s.queue = nil
	s.reverseGraph = reverseChildGraph{}
	s.excludedAncs = nil
	s.sinceCutAncs = nil
	s.directExcluded = nil
	s.directSinceCut = nil
	s.committerTimes = nil
	s.gt = nil
}

func (s *Stream) finishComplete() {
	s.done = true
	s.snapshotAndRelease()
}

func (s *Stream) finishWithError(err error) (Range, bool, error) {
	s.done = true
	s.terminalErr = err
	s.pendingRanges = nil
	s.snapshotAndRelease()
	return Range{}, false, err
}

// Next advances attribution lazily until the next resolved [Range] is ready,
// returning (Range{}, false, nil) on normal completion or (Range{}, false, err)
// on failure. Terminal completion and failure states are sticky across
// subsequent calls.
func (s *Stream) Next(ctx context.Context) (Range, bool, error) {
	if s == nil {
		panic(panicNilStream)
	}
	if s.closed {
		panic(panicClosedStream)
	}
	assertContext(ctx)

	if len(s.pendingRanges) > 0 && s.terminalErr == nil {
		r := s.pendingRanges[0]
		s.pendingRanges = s.pendingRanges[1:]
		if len(s.pendingRanges) == 0 && s.done {
			s.pendingRanges = nil
		}
		return r, true, nil
	}
	if s.done {
		return Range{}, false, s.terminalErr
	}
	if err := ctx.Err(); err != nil {
		return s.finishWithError(err)
	}

	opCtx := ctx
	if !s.opts.AllowPromisorFetch {
		opCtx = promisor.WithoutFetch(ctx)
	}
	opCtx = shallow.WithQueryCache(opCtx)

	for len(s.pendingRanges) == 0 {
		if err := ctx.Err(); err != nil {
			return s.finishWithError(err)
		}

		if !s.hasActiveCommit {
			qc, ok := s.queue.popCommit()
			if !ok {
				s.finishComplete()
				return Range{}, false, nil
			}
			s.activeCommit = qc
			s.hasActiveCommit = true
		}

		suspect := s.nextPendingOrigin(s.activeCommit.key)
		if suspect == nil {
			s.hasActiveCommit = false
			continue
		}

		if err := s.stepSuspectOrigin(opCtx, s.activeCommit, suspect); err != nil {
			if isContextErr(ctx, err) && ctx.Err() != nil {
				return s.finishWithError(ctx.Err())
			}
			return s.finishWithError(err)
		}
	}

	r := s.pendingRanges[0]
	s.pendingRanges = s.pendingRanges[1:]
	return r, true, nil
}

func (s *Stream) nextPendingOrigin(key commitKey) *originSuspect {
	for _, o := range s.originsByCommit[key] {
		if len(o.suspects) > 0 {
			return o
		}
	}
	return nil
}

func (s *Stream) getOrigin(commit object.Commit, path string) *originSuspect {
	key := commitKey{id: commit.ID()}
	list := s.originsByCommit[key]
	for i, o := range list {
		if o.path == path {
			if i > 0 {
				copy(list[1:i+1], list[0:i])
				list[0] = o
			}
			return o
		}
	}
	s.nextOriginOrder++
	o := &originSuspect{
		orderID: s.nextOriginOrder,
		commit:  commit,
		path:    path,
	}
	list = slices.Insert(list, 0, o)
	s.originsByCommit[key] = list
	return o
}

func (s *Stream) findExistingOrigin(commit object.Commit, path string) *originSuspect {
	key := commitKey{id: commit.ID()}
	for _, o := range s.originsByCommit[key] {
		if o.path == path {
			return o
		}
	}
	return nil
}

func (s *Stream) originReferencedInSlice(target *originSuspect, entries []*lineSuspect) bool {
	for _, e := range entries {
		if e.suspect == target {
			return true
		}
	}
	return false
}

func (s *Stream) pruneOriginIfUnused(o *originSuspect, extraEntries []*lineSuspect) {
	if o == nil || o.uncommitted || o.guilty || o.pinned > 0 || len(o.suspects) > 0 {
		return
	}
	if s.originReferencedInSlice(o, extraEntries) {
		return
	}
	key := keyForOrigin(o)
	list := s.originsByCommit[key]
	idx := slices.Index(list, o)
	if idx >= 0 {
		s.originsByCommit[key] = slices.Delete(list, idx, idx+1)
	}
}

func (s *Stream) commitTime(ctx context.Context, c object.Commit) (int64, error) {
	id := c.ID()
	if ts, ok := s.committerTimes[id]; ok {
		return ts, nil
	}
	ts, present, err := s.gt.CommitterTime(ctx, c, true, false)
	if err != nil {
		return 0, err
	}
	if !present {
		return 0, &promisor.PromisedError{ID: id}
	}
	s.committerTimes[id] = ts
	return ts, nil
}

func (s *Stream) enqueueOriginCommit(ctx context.Context, o *originSuspect) error {
	key := keyForOrigin(o)
	if o.uncommitted {
		s.queue.pushCommit(key, nil, 0)
		return nil
	}
	ts, err := s.commitTime(ctx, o.commit)
	if err != nil {
		return err
	}
	s.queue.pushCommit(key, o.commit, ts)
	return nil
}

func (s *Stream) queueBlames(ctx context.Context, porigin *originSuspect, sorted []*lineSuspect) error {
	if len(sorted) == 0 {
		return nil
	}
	if len(porigin.suspects) > 0 {
		porigin.suspects = mergeSuspectLists(porigin.suspects, sorted)
		return nil
	}
	key := keyForOrigin(porigin)
	for _, o := range s.originsByCommit[key] {
		if len(o.suspects) > 0 {
			porigin.suspects = sorted
			return nil
		}
	}
	porigin.suspects = sorted
	return s.enqueueOriginCommit(ctx, porigin)
}

func mergeSuspectLists(a, b []*lineSuspect) []*lineSuspect {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make([]*lineSuspect, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i].sLno <= b[j].sLno {
			out = append(out, a[i])
			i++
		} else {
			out = append(out, b[j])
			j++
		}
	}
	out = append(out, a[i:]...)
	out = append(out, b[j:]...)
	return out
}

func (s *Stream) stepSuspectOrigin(ctx context.Context, qc queuedCommit, suspect *originSuspect) error {
	suspect.pinned++
	defer func() {
		suspect.pinned--
	}()

	var boundary BoundaryKind
	var isRoot bool

	if suspect.uncommitted {
		if err := s.attributeOrigin(ctx, suspect); err != nil {
			return err
		}
	} else {
		cid := suspect.commit.ID()
		isShallowCut := false
		if _, ok := s.shallowSet[cid]; ok {
			isShallowCut = true
		}

		if s.reverse {
			if err := s.attributeOrigin(ctx, suspect); err != nil {
				return err
			}
			if cid == s.startID {
				boundary = BoundaryExcluded
			} else if _, ok := s.directSinceCut[cid]; ok {
				boundary = BoundarySince
			}
			if len(suspect.suspects) > 0 {
				if !isShallowCut && suspect.parentState != 0 {
					isRoot = suspect.parentState == 1
				} else {
					var err error
					isRoot, err = s.isParentlessRootCommit(ctx, suspect.commit, isShallowCut)
					if err != nil {
						return err
					}
				}
			}
		} else {
			_, isExcluded := s.directExcluded[cid]
			if !isExcluded && s.excludedAncs != nil {
				var err error
				isExcluded, err = s.excludedAncs.Contains(ctx, suspect.commit)
				if err != nil {
					return err
				}
			}
			_, isSinceCut := s.directSinceCut[cid]
			if !isExcluded && !isSinceCut && s.sinceCutAncs != nil {
				var err error
				isSinceCut, err = s.sinceCutAncs.Contains(ctx, suspect.commit)
				if err != nil {
					return err
				}
			}
			if !isExcluded && !isSinceCut {
				if since, hasSince := s.opts.Since.Get(); hasSince && qc.committerTime < since {
					isSinceCut = true
				}
			}

			if isExcluded {
				boundary = BoundaryExcluded
				if s.excludedAncs != nil {
					if err := s.excludedAncs.Add(ctx, suspect.commit); err != nil {
						return err
					}
				}
			} else if isSinceCut {
				boundary = BoundarySince
				if s.sinceCutAncs != nil {
					if err := s.sinceCutAncs.Add(ctx, suspect.commit); err != nil {
						return err
					}
				}
			} else if isShallowCut {
				boundary = BoundaryShallow
			} else {
				if err := s.attributeOrigin(ctx, suspect); err != nil {
					return err
				}
			}

			if len(suspect.suspects) > 0 {
				if !isShallowCut && suspect.parentState != 0 {
					isRoot = suspect.parentState == 1
				} else {
					var err error
					isRoot, err = s.isParentlessRootCommit(ctx, suspect.commit, isShallowCut)
					if err != nil {
						return err
					}
				}
			}
		}
	}

	if len(suspect.suspects) > 0 {
		suspect.guilty = true
		var prev PreviousOrigin
		if suspect.previous != nil {
			prev = PreviousOrigin{
				CommitID: suspect.previous.commit.ID(),
				Path:     suspect.previous.path,
			}
		}
		var cid object.ID
		if !suspect.uncommitted {
			cid = suspect.commit.ID()
		}
		for _, ent := range suspect.suspects {
			s.pendingRanges = append(s.pendingRanges, Range{
				CommitID:      cid,
				Uncommitted:   suspect.uncommitted,
				OrigPath:      suspect.path,
				OrigStart:     ent.sLno,
				FinalStart:    ent.lno,
				LineCount:     ent.numLines,
				GroupBoundary: true,
				Root:          isRoot,
				Boundary:      boundary,
				Ignored:       ent.ignored,
				Unblamable:    ent.unblamable,
				Previous:      prev,
			})
		}
		suspect.suspects = nil
	} else if !suspect.guilty && suspect.previous != nil {
		prev := suspect.previous
		suspect.previous = nil
		prev.pinned--
		s.pruneOriginIfUnused(prev, nil)
	}
	suspect.dropBlob()
	return nil
}

func (s *Stream) isParentlessRootCommit(ctx context.Context, c object.Commit, isShallowCut bool) (bool, error) {
	if isShallowCut {
		stored, err := revision.StoredParents(ctx, c)
		if err != nil {
			return false, err
		}
		return len(stored) == 0, nil
	}
	parents, err := c.Parents(ctx)
	if err != nil {
		return false, err
	}
	return len(parents) == 0, nil
}

func (s *Stream) scapegoats(ctx context.Context, origin *originSuspect) ([]object.Commit, error) {
	if origin.uncommitted {
		return origin.virtuals, nil
	}
	if s.reverse {
		return s.reverseGraph.children[origin.commit.ID()], nil
	}
	parents, present, err := s.gt.ExpandParents(ctx, origin.commit, revision.ExpandParentsOptions{
		Started:         true,
		FirstParentOnly: s.opts.FirstParent,
		CheckCycles:     true,
	})
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	if len(parents) == 0 {
		return nil, nil
	}
	origin.parentState = 2
	n := 0
	for _, p := range parents {
		pPresent, err := s.gt.ProbePresent(ctx, p, true, false)
		if err != nil {
			return nil, err
		}
		if pPresent {
			parents[n] = p
			n++
		}
	}
	clear(parents[n:])
	return parents[:n], nil
}

func (s *Stream) originTree(ctx context.Context, o *originSuspect) (object.Tree, error) {
	if o.uncommitted {
		return o.virtualTree, nil
	}
	tr, err := o.commit.Tree(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(o.commit.ID(), err)
	}
	if tr != nil {
		if bound, ok := object.BindReader(tr, s.objs).(object.Tree); ok {
			tr = bound
		}
	}
	return tr, nil
}

func sameFileKindCategory(a, b object.Mode) bool {
	ia, okA := diff.InterpretedMode(a)
	ib, okB := diff.InterpretedMode(b)
	if !okA || !okB {
		return false
	}
	isRegA := ia == object.ModeRegular || ia == object.ModeExecutable
	isRegB := ib == object.ModeRegular || ib == object.ModeExecutable
	if isRegA && isRegB {
		return true
	}
	return ia == object.ModeSymlink && ib == object.ModeSymlink
}

func (s *Stream) findSamePathOrigin(
	ctx context.Context,
	parent object.Commit,
	origin *originSuspect,
) (*originSuspect, error) {
	if existing := s.findExistingOrigin(parent, origin.path); existing != nil {
		return existing, nil
	}

	parentTree, err := parent.Tree(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(parent.ID(), err)
	}
	if parentTree == nil {
		return nil, nil
	}
	if bound, ok := object.BindReader(parentTree, s.objs).(object.Tree); ok {
		parentTree = bound
	}

	origTree, err := s.originTree(ctx, origin)
	if err != nil {
		return nil, err
	}
	if origTree != nil && parentTree.ID() == origTree.ID() {
		porigin := s.getOrigin(parent, origin.path)
		porigin.blobID = origin.blobID
		porigin.mode = origin.mode
		if porigin.inlineBlob == nil && origin.inlineBlob != nil {
			porigin.inlineBlob = origin.inlineBlob
		}
		return porigin, nil
	}

	entry, err := object.LookupPath(ctx, parentTree, origin.path)
	if err != nil {
		if errors.Is(err, object.ErrMissingField) {
			return nil, nil
		}
		return nil, err
	}
	if !sameFileKindCategory(entry.Mode(), origin.mode) {
		return nil, nil
	}

	porigin := s.getOrigin(parent, origin.path)
	porigin.blobID = entry.TargetID()
	porigin.mode = entry.Mode()
	if inlineObj := inlineEntryObject(entry); inlineObj != nil && porigin.inlineBlob == nil {
		porigin.inlineBlob = inlineObj
	}
	return porigin, nil
}

func (s *Stream) findRenamedOrigin(
	ctx context.Context,
	parent object.Commit,
	origin *originSuspect,
) (*originSuspect, error) {
	parentTree, err := parent.Tree(ctx)
	if err != nil {
		return nil, object.AttachSourceErrorID(parent.ID(), err)
	}
	if parentTree != nil {
		if bound, ok := object.BindReader(parentTree, s.objs).(object.Tree); ok {
			parentTree = bound
		}
	}

	origTree, err := s.originTree(ctx, origin)
	if err != nil {
		return nil, err
	}

	diffs, err := diff.Trees(ctx, parentTree, origTree, diff.DefaultTreeWalkOptions())
	if err != nil {
		return nil, err
	}
	if len(diffs) == 0 {
		return nil, nil
	}

	gitDetOpts := diff.DefaultGitDetectionOptions()
	gitDetOpts.Mode = diff.DetectRenames
	gitDetOpts.SingleFollow = origin.path
	gitDetOpts.Binary = s.opts.Binary

	detOpts := diff.DefaultDetectionOptions()
	detOpts.Policy = diff.GitDetectionPolicy(gitDetOpts)
	detOpts.Content = diff.ReaderContentSource(s.objs)

	rep, err := diff.Detect(ctx, diffs, detOpts)
	if err != nil {
		return nil, err
	}

	for _, d := range rep.Differences {
		if (d.Status == diff.StatusRenamed || d.Status == diff.StatusCopied) &&
			d.New.Present && d.Old.Present && d.New.Path == origin.path {
			porigin := s.getOrigin(parent, d.Old.Path)
			porigin.blobID = d.Old.ID
			porigin.mode = d.Old.Mode
			if inlineObj := inlineEntryObject(d.Old.Entry); inlineObj != nil && porigin.inlineBlob == nil {
				porigin.inlineBlob = inlineObj
			}
			return porigin, nil
		}
	}
	return nil, nil
}

func (s *Stream) transferAllSuspects(ctx context.Context, origin, porigin *originSuspect) error {
	if porigin.blobID == origin.blobID && porigin.inlineBlob == nil && origin.inlineBlob != nil {
		porigin.inlineBlob = origin.inlineBlob
	}
	if !porigin.dataLoaded && origin.dataLoaded && !origin.uncommitted {
		porigin.data = origin.data
		porigin.dataLoaded = true
		origin.data = nil
		origin.dataLoaded = false
	}
	suspects := origin.suspects
	origin.suspects = nil
	for _, e := range suspects {
		e.suspect = porigin
	}
	return s.queueBlames(ctx, porigin, suspects)
}

func (s *Stream) loadOriginBytes(ctx context.Context, o *originSuspect, withLineSlices bool) ([]byte, error) {
	if !o.dataLoaded {
		obj, err := s.objs.Object(ctx, o.blobID)
		if err != nil {
			if !errors.Is(err, promisor.ErrPromised) && errors.Is(err, object.ErrNotFound) && o.inlineBlob != nil {
				obj = o.inlineBlob
				err = nil
			}
			if err != nil {
				return nil, object.AttachSourceErrorID(o.blobID, err)
			}
		}
		if obj.Kind() != object.KindBlob {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       o.blobID,
				Expected: object.KindBlob,
				Actual:   obj.Kind(),
			}
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			return nil, err
		}
		if s.opts.Textconv != nil && o.mode != object.ModeSymlink {
			converted, err := s.opts.Textconv(ctx, content.TextconvInput{
				Path:             o.path,
				SideID:           o.blobID,
				Content:          raw,
				AllowProgramExec: s.opts.AllowProgramExec,
			})
			if err != nil {
				if isContextErr(ctx, err) {
					return nil, ctx.Err()
				}
				return nil, err
			}
			raw = converted
		}
		o.data = raw
		o.dataLoaded = true
	}
	if withLineSlices && o.lineSlices == nil {
		o.lineSlices = splitByteLines(o.data)
	}
	return o.data, nil
}

func (s *Stream) diffBytes(ctx context.Context, oldBytes, newBytes []byte) ([]diffHunk, error) {
	if int64(len(oldBytes)) > lines.DefaultMaxComparisonSize {
		return nil, &lines.ComparisonTooLargeError{
			Side:  lines.SideOld,
			Size:  int64(len(oldBytes)),
			Limit: lines.DefaultMaxComparisonSize,
		}
	}
	if int64(len(newBytes)) > lines.DefaultMaxComparisonSize {
		return nil, &lines.ComparisonTooLargeError{
			Side:  lines.SideNew,
			Size:  int64(len(newBytes)),
			Limit: lines.DefaultMaxComparisonSize,
		}
	}

	workOldBytes, workNewBytes := lines.TrimCommonTail(oldBytes, newBytes)

	rule := lines.ExactIdentity()
	if s.opts.IgnoreWhitespace {
		rule = lines.WhitespaceIdentity(lines.IgnoreAllSpace)
	}
	oldLines, newLines := lines.SplitAndClassifyLines(workOldBytes, workNewBytes, rule)

	alg := s.opts.Algorithm
	if alg == nil {
		alg = lines.Myers()
	}

	pairs, err := alg.Diff(ctx, oldLines, newLines)
	if err != nil {
		if isContextErr(ctx, err) && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var algFailed *lines.LineAlgorithmFailedError
		var invLine *lines.InvalidLineOptionsError
		if errors.As(err, &algFailed) || errors.As(err, &invLine) {
			return nil, err
		}
		return nil, &lines.LineAlgorithmFailedError{
			Algorithm: lines.AlgorithmName(alg),
			Cause:     err,
		}
	}

	if err := lines.ValidatePartition(oldLines, newLines, pairs); err != nil {
		return nil, err
	}

	if len(oldLines) > 0 || len(newLines) > 0 {
		rediffer, _ := alg.(lines.MergedGroupRediffer)
		pairs, err = lines.CompactChanges(ctx, oldLines, newLines, pairs, s.opts.IndentHeuristic, rediffer)
		if err != nil {
			return nil, err
		}
	}

	var hunks []diffHunk
	for _, p := range pairs {
		if p.Matched {
			continue
		}
		hunks = append(hunks, diffHunk{
			startA: p.Old.Start,
			countA: p.Old.Count,
			startB: p.New.Start,
			countB: p.New.Count,
		})
	}
	return hunks, nil
}

func splitSuspectAt(e *lineSuspect, firstLen int, newSuspect *originSuspect) *lineSuspect {
	rest := &lineSuspect{
		suspect:    newSuspect,
		ignored:    e.ignored,
		unblamable: e.unblamable,
		lno:        e.lno + firstLen,
		sLno:       e.sLno + firstLen,
		numLines:   e.numLines - firstLen,
	}
	e.numLines = firstLen
	e.score = 0
	e.scored = false
	return rest
}

func carveIgnoredSuspect(
	e *lineSuspect,
	parent *originSuspect,
	retained *[]*lineSuspect,
	passed *[]*lineSuspect,
	assigns []ignoredLineAssignment,
) {
	entryLen := 1
	nrLines := e.numLines
	cur := e
	for i := range nrLines {
		var next *lineSuspect
		if i+1 < nrLines {
			if assigns[i].toParent == assigns[i+1].toParent && assigns[i].sLno+1 == assigns[i+1].sLno {
				entryLen++
				continue
			}
			next = splitSuspectAt(cur, entryLen, cur.suspect)
		}
		if assigns[i].toParent {
			cur.ignored = true
			cur.unblamable = false
			cur.suspect = parent
			cur.sLno = assigns[i-entryLen+1].sLno
			*passed = append(*passed, cur)
		} else {
			cur.unblamable = true
			*retained = append(*retained, cur)
		}
		cur = next
		entryLen = 1
	}
}

func (s *Stream) applyDiffChunk(
	retained *[]*lineSuspect,
	cursor *[]*lineSuspect,
	passed *[]*lineSuspect,
	tlno, offset, same, parentLen int,
	parent, target *originSuspect,
	ignoreDiffs bool,
) {
	cur := *cursor
	var splitBefore []*lineSuspect
	for len(cur) > 0 && cur[0].sLno < tlno {
		e := cur[0]
		cur = cur[1:]
		if e.sLno+e.numLines > tlno {
			second := splitSuspectAt(e, tlno-e.sLno, e.suspect)
			splitBefore = append(splitBefore, second)
		}
		e.suspect = parent
		e.unblamable = false
		e.sLno += offset
		*passed = append(*passed, e)
	}
	if len(splitBefore) > 0 {
		cur = append(splitBefore, cur...)
	}

	var assigns []ignoredLineAssignment
	if ignoreDiffs && same-tlno > 0 && len(cur) > 0 && cur[0].sLno < same {
		pStart := max(0, min(tlno+offset, len(parent.lineSlices)))
		pCount := max(0, min(parentLen, len(parent.lineSlices)-pStart))
		var mapped []int
		if s.opts.IgnoredLineMatcher != nil {
			req := IgnoredLineRequest{
				ParentLines: slices.Clone(parent.lineSlices),
				TargetLines: slices.Clone(target.lineSlices),
				ParentStart: pStart,
				ParentCount: pCount,
				TargetStart: tlno,
				TargetCount: same - tlno,
			}
			mapped = s.opts.IgnoredLineMatcher.MatchIgnoredLines(req)
		} else {
			mapped = matchIgnoredLinesDefault(IgnoredLineRequest{
				ParentLines: parent.lineSlices,
				TargetLines: target.lineSlices,
				ParentStart: pStart,
				ParentCount: pCount,
				TargetStart: tlno,
				TargetCount: same - tlno,
			})
		}
		assigns = buildIgnoredAssignments(mapped, len(parent.lineSlices), tlno, same-tlno)
	}

	var afterSame []*lineSuspect
	for len(cur) > 0 && cur[0].sLno < same {
		e := cur[0]
		cur = cur[1:]
		if e.sLno+e.numLines > same {
			rest := splitSuspectAt(e, same-e.sLno, e.suspect)
			afterSame = append(afterSame, rest)
		}
		if ignoreDiffs {
			carveIgnoredSuspect(e, parent, retained, passed, assigns[e.sLno-tlno:])
		} else {
			*retained = append(*retained, e)
		}
	}
	if len(afterSame) > 0 {
		cur = append(afterSame, cur...)
	}
	*cursor = cur
}

func (s *Stream) diffOriginPair(
	ctx context.Context,
	target, parent *originSuspect,
	ignoreDiffs bool,
) error {
	if len(target.suspects) == 0 {
		return nil
	}

	parentBytes, err := s.loadOriginBytes(ctx, parent, ignoreDiffs)
	if err != nil {
		return err
	}
	targetBytes, err := s.loadOriginBytes(ctx, target, ignoreDiffs)
	if err != nil {
		return err
	}

	hunks, err := s.diffBytes(ctx, parentBytes, targetBytes)
	if err != nil {
		return err
	}

	var (
		retained []*lineSuspect
		passed   []*lineSuspect
		cursor   = target.suspects
		offset   = 0
	)
	for _, h := range hunks {
		tlno := h.startB
		chunkOffset := h.startA - h.startB
		same := h.startB + h.countB
		s.applyDiffChunk(&retained, &cursor, &passed, tlno, chunkOffset, same, h.countA, parent, target, ignoreDiffs)
		offset = (h.startA + h.countA) - (h.startB + h.countB)
	}
	for _, e := range cursor {
		e.suspect = parent
		e.unblamable = false
		e.sLno += offset
		passed = append(passed, e)
	}
	if ignoreDiffs {
		sortSuspectsBySourceLine(retained)
		sortSuspectsBySourceLine(passed)
	}
	target.suspects = retained

	return s.queueBlames(ctx, parent, passed)
}

func (s *Stream) distributeBlames(ctx context.Context, blamed []*lineSuspect) error {
	if len(blamed) == 0 {
		return nil
	}
	slices.SortStableFunc(blamed, func(a, b *lineSuspect) int {
		if c := cmp.Compare(a.suspect.orderID, b.suspect.orderID); c != 0 {
			return c
		}
		return cmp.Compare(a.sLno, b.sLno)
	})

	for i := 0; i < len(blamed); {
		porigin := blamed[i].suspect
		j := i + 1
		for j < len(blamed) && blamed[j].suspect == porigin {
			j++
		}
		if err := s.queueBlames(ctx, porigin, blamed[i:j]); err != nil {
			return err
		}
		i = j
	}
	return nil
}

func (s *Stream) attributeOrigin(ctx context.Context, origin *originSuspect) error {
	scapegoats, err := s.scapegoats(ctx, origin)
	if err != nil || len(scapegoats) == 0 {
		return err
	}

	var sgOriginsBuf [4]*originSuspect
	var sgOrigins []*originSuspect
	var sgOriginPathsBuf [4]string
	var sgOriginPaths []string
	if len(scapegoats) <= len(sgOriginsBuf) {
		sgOrigins = sgOriginsBuf[:len(scapegoats)]
		sgOriginPaths = sgOriginPathsBuf[:len(scapegoats)]
	} else {
		sgOrigins = make([]*originSuspect, len(scapegoats))
		sgOriginPaths = make([]string, len(scapegoats))
	}
	var blamed []*lineSuspect
	defer func() {
		for _, po := range sgOrigins {
			if po == nil {
				continue
			}
			po.pinned--
			if len(po.suspects) == 0 {
				po.dropBlob()
			}
			s.pruneOriginIfUnused(po, nil)
		}
	}()

	maxPass := 1
	if s.opts.FollowRenames {
		maxPass = 2
	}

	for pass := range maxPass {
		for i, sg := range scapegoats {
			if sgOriginPaths[i] != "" {
				continue
			}
			var porigin *originSuspect
			if pass == 0 {
				if i == 0 && !origin.uncommitted && !s.reverse && s.findExistingOrigin(sg, origin.path) == nil {
					mayChanged, mErr := s.gt.MayContainChangedPathFirstParent(ctx, origin.commit, sg.ID(), origin.path)
					if mErr != nil {
						return mErr
					}
					if !mayChanged {
						porigin = s.getOrigin(sg, origin.path)
						porigin.blobID = origin.blobID
						porigin.mode = origin.mode
						if porigin.inlineBlob == nil && origin.inlineBlob != nil {
							porigin.inlineBlob = origin.inlineBlob
						}
					}
				}
				if porigin == nil {
					porigin, err = s.findSamePathOrigin(ctx, sg, origin)
				}
			} else {
				porigin, err = s.findRenamedOrigin(ctx, sg, origin)
			}
			if err != nil {
				return err
			}
			if porigin == nil {
				continue
			}
			if porigin.blobID == origin.blobID {
				porigin.pinned++
				err := s.transferAllSuspects(ctx, origin, porigin)
				porigin.pinned--
				if len(porigin.suspects) == 0 {
					porigin.dropBlob()
				}
				s.pruneOriginIfUnused(porigin, nil)
				return err
			}
			sgOriginPaths[i] = porigin.path
			duplicateBlob := false
			for j := range i {
				if sgOrigins[j] != nil && sgOrigins[j].blobID == porigin.blobID {
					duplicateBlob = true
					break
				}
			}
			if !duplicateBlob {
				porigin.pinned++
				sgOrigins[i] = porigin
			} else {
				s.pruneOriginIfUnused(porigin, nil)
			}
		}
	}

	for _, porigin := range sgOrigins {
		if porigin == nil {
			continue
		}
		if origin.previous == nil {
			porigin.pinned++
			origin.previous = porigin
		}
		if err := s.diffOriginPair(ctx, origin, porigin, false); err != nil {
			return err
		}
		if len(origin.suspects) == 0 {
			return nil
		}
	}

	if !origin.uncommitted && len(s.ignoreSet) > 0 {
		if _, isIgnored := s.ignoreSet[origin.commit.ID()]; isIgnored {
			for _, porigin := range sgOrigins {
				if porigin == nil {
					continue
				}
				err := s.diffOriginPair(ctx, origin, porigin, true)
				porigin.dropBlob()
				if err != nil {
					return err
				}
				if len(origin.suspects) == 0 {
					return nil
				}
			}
		}
	}

	if s.detectMoves && len(origin.suspects) > 0 {
		for _, porigin := range sgOrigins {
			if porigin == nil {
				continue
			}
			if err := s.passMovedLines(ctx, &blamed, origin, porigin); err != nil {
				return err
			}
			if len(origin.suspects) == 0 {
				break
			}
		}
	}

	if s.opts.CopyScope != CopyNone && len(origin.suspects) > 0 {
		for i, sg := range scapegoats {
			if err := s.passCopiedLines(ctx, &blamed, origin, sg, sgOriginPaths[i]); err != nil {
				return err
			}
			if len(origin.suspects) == 0 {
				break
			}
		}
	}

	return s.distributeBlames(ctx, blamed)
}

func canCoalesceRanges(a, b Range) bool {
	return a.Uncommitted == b.Uncommitted &&
		a.CommitID == b.CommitID &&
		a.OrigPath == b.OrigPath &&
		a.Previous == b.Previous &&
		a.Ignored == b.Ignored &&
		a.Unblamable == b.Unblamable &&
		a.Root == b.Root &&
		a.Boundary == b.Boundary &&
		a.OrigStart+a.LineCount == b.OrigStart &&
		a.FinalStart+a.LineCount == b.FinalStart
}

// Blame runs line-origin attribution to completion, sorting collected ranges by
// FinalStart and coalescing contiguous ranges attributed to the same origin and
// flags.
func Blame(ctx context.Context, objs object.Reader, req Request) (Result, error) {
	if ctx != nil {
		ctx = shallow.WithQueryCache(ctx)
	}
	stream, err := Open(ctx, objs, req)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = stream.Close() }()

	var collected []Range
	for {
		r, ok, err := stream.Next(ctx)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			break
		}
		collected = append(collected, r)
	}
	rep := stream.Report()

	if len(collected) == 0 {
		return Result{Report: rep}, nil
	}

	slices.SortFunc(collected, func(a, b Range) int {
		return cmp.Compare(a.FinalStart, b.FinalStart)
	})

	coalesced := make([]Range, 0, len(collected))
	for _, r := range collected {
		r.GroupBoundary = true
		if n := len(coalesced); n > 0 && canCoalesceRanges(coalesced[n-1], r) {
			coalesced[n-1].LineCount += r.LineCount
		} else {
			coalesced = append(coalesced, r)
		}
	}

	return Result{
		Ranges: coalesced,
		Report: rep,
	}, nil
}
