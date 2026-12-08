package lines

import (
	"context"
	"fmt"
	"math"
)

const (
	// DefaultContextLines is the default number of surrounding context lines per
	// hunk (-U3).
	DefaultContextLines = 3
	// MaxFuncnameLen is the 80-byte maximum length for hunk function headings.
	MaxFuncnameLen = 80
)

// LineMatcher evaluates whether a line (including its terminal '\n' when
// present) matches an ignore-matching-lines (-I) predicate.
type LineMatcher interface {
	MatchLine(ctx context.Context, line string) (bool, error)
}

// LineMatcherFunc adapts a function to LineMatcher.
type LineMatcherFunc func(ctx context.Context, line string) (bool, error)

// MatchLine calls f(ctx, line), or returns (false, ctx.Err()) when f is nil.
func (f LineMatcherFunc) MatchLine(ctx context.Context, line string) (bool, error) {
	if ctx == nil {
		panic("lines: nil context.Context in MatchLine is misuse")
	}
	if f == nil {
		return false, ctx.Err()
	}
	return f(ctx, line)
}

// FuncnameFinder evaluates whether a line is a function heading and returns its
// formatted heading text.
type FuncnameFinder interface {
	FindFuncname(ctx context.Context, line string) (heading string, matched bool, err error)
}

// FuncnameFinderFunc adapts a function to FuncnameFinder.
type FuncnameFinderFunc func(ctx context.Context, line string) (heading string, matched bool, err error)

// FindFuncname calls f(ctx, line), or returns ("", false, ctx.Err()) when f is nil.
func (f FuncnameFinderFunc) FindFuncname(ctx context.Context, line string) (string, bool, error) {
	if ctx == nil {
		panic("lines: nil context.Context in FindFuncname is misuse")
	}
	if f == nil {
		return "", false, ctx.Err()
	}
	return f(ctx, line)
}

// DefaultFuncnameFinder returns the built-in default function-heading
// recognizer, which matches any line starting with an ASCII letter, '_', or
// '$', truncates to 80 bytes, and strips trailing Git whitespace (' ', '\t',
// '\r', '\n') while preserving '\v' and '\f'.
func DefaultFuncnameFinder() FuncnameFinder {
	return defaultFuncnameFinder{}
}

// IsDefaultFuncnameFinder reports whether f is the built-in default
// function-heading recognizer returned by DefaultFuncnameFinder.
func IsDefaultFuncnameFinder(f FuncnameFinder) bool {
	_, ok := f.(defaultFuncnameFinder)
	return ok
}

type defaultFuncnameFinder struct{}

func (defaultFuncnameFinder) FindFuncname(ctx context.Context, line string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if len(line) == 0 {
		return "", false, nil
	}
	c := line[0]
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$' {
		return FormatHeadingText(line), true, nil
	}
	return "", false, nil
}

// FormatHeadingText truncates s to MaxFuncnameLen (80 bytes) and strips
// trailing Git whitespace bytes (' ', '\t', '\r', '\n'), preserving '\v' and
// '\f'.
func FormatHeadingText(s string) string {
	if len(s) > MaxFuncnameLen {
		s = s[:MaxFuncnameLen]
	}
	end := len(s)
	for end > 0 && IsGitSpace(s[end-1]) {
		end--
	}
	return s[:end]
}

// Options configures the line-comparison profile. Zero values represent literal
// off/zero/unset states; use DefaultOptions for standard defaults.
type Options struct {
	// Algorithm selects the line-diff partitioning algorithm. When nil, Myers is
	// used.
	Algorithm Algorithm
	// Whitespace configures whitespace identity normalization and
	// --ignore-blank-lines.
	Whitespace WhitespaceFlags
	// Identity overrides the line equivalence rule when non-nil; when nil,
	// WhitespaceIdentity(Whitespace) is used.
	Identity IdentityRule
	// IndentHeuristic enables (true) or disables (false) the boundary-compaction
	// indent heuristic.
	IndentHeuristic bool
	// ContextLines sets the non-negative number of surrounding context lines
	// (-U<n>; 0 means zero context).
	ContextLines int
	// InterHunkContextLines sets the non-negative maximum number of unchanged lines
	// between hunks that will be merged into a single hunk
	// (--inter-hunk-context=<n>).
	InterHunkContextLines int
	// FunctionContext extends each hunk to encompass the entire surrounding
	// function (-W / --function-context).
	FunctionContext bool
	// Funcname recognizes function-heading lines for hunk headers and
	// FunctionContext. When nil, hunk-header function headings are omitted and
	// FunctionContext (when enabled) falls back to DefaultFuncnameFinder.
	Funcname FuncnameFinder
	// IgnoreLines holds predicates (-I / --ignore-matching-lines) that mark edits
	// ignorable when every added and removed line matches at least one predicate.
	IgnoreLines []LineMatcher
	// MaxComparisonSize bounds the byte size of each input side in CompareBytes; 0
	// permits only empty inputs.
	MaxComparisonSize int64
}

// DefaultOptions returns a new Options value populated with standard default
// line-comparison settings.
func DefaultOptions() Options {
	return Options{
		Algorithm:         Myers(),
		Whitespace:        WhitespaceNone,
		IndentHeuristic:   true,
		ContextLines:      DefaultContextLines,
		Funcname:          DefaultFuncnameFinder(),
		MaxComparisonSize: DefaultMaxComparisonSize,
	}
}

type resolvedOptions struct {
	algorithm         Algorithm
	whitespace        WhitespaceFlags
	identity          IdentityRule
	indentHeuristic   bool
	contextLines      int
	interHunkContext  int
	functionContext   bool
	funcname          FuncnameFinder
	emitFuncnames     bool
	ignoreLines       []LineMatcher
	maxComparisonSize int64
}

func resolveOptions(opts Options) (resolvedOptions, error) {
	if opts.Whitespace&^whitespaceKnownMask != 0 {
		return resolvedOptions{}, &InvalidLineOptionsError{
			Option: "Whitespace",
			Value:  fmt.Sprintf("0x%x", uint32(opts.Whitespace)),
			Reason: "unknown whitespace flag bits",
		}
	}

	if opts.ContextLines < 0 {
		return resolvedOptions{}, &InvalidLineOptionsError{
			Option: "ContextLines",
			Value:  fmt.Sprintf("%d", opts.ContextLines),
			Reason: "context line count must be non-negative",
		}
	}

	if opts.InterHunkContextLines < 0 {
		return resolvedOptions{}, &InvalidLineOptionsError{
			Option: "InterHunkContextLines",
			Value:  fmt.Sprintf("%d", opts.InterHunkContextLines),
			Reason: "inter-hunk context line count must be non-negative",
		}
	}

	if opts.MaxComparisonSize < 0 {
		return resolvedOptions{}, &InvalidLineOptionsError{
			Option: "MaxComparisonSize",
			Value:  fmt.Sprintf("%d", opts.MaxComparisonSize),
			Reason: "comparison size limit must be non-negative",
		}
	}

	for i, m := range opts.IgnoreLines {
		if m == nil {
			return resolvedOptions{}, &InvalidLineOptionsError{
				Option: fmt.Sprintf("IgnoreLines[%d]", i),
				Reason: "ignore-lines matcher must not be nil",
			}
		}
	}

	alg := opts.Algorithm
	if alg == nil {
		alg = Myers()
	}

	ident := opts.Identity
	if ident == nil {
		ident = WhitespaceIdentity(opts.Whitespace)
	}

	emitFuncnames := opts.Funcname != nil
	fnFinder := opts.Funcname
	if fnFinder == nil && opts.FunctionContext {
		fnFinder = DefaultFuncnameFinder()
	}

	return resolvedOptions{
		algorithm:         alg,
		whitespace:        opts.Whitespace,
		identity:          ident,
		indentHeuristic:   opts.IndentHeuristic,
		contextLines:      opts.ContextLines,
		interHunkContext:  opts.InterHunkContextLines,
		functionContext:   opts.FunctionContext,
		funcname:          fnFinder,
		emitFuncnames:     emitFuncnames,
		ignoreLines:       opts.IgnoreLines,
		maxComparisonSize: opts.MaxComparisonSize,
	}, nil
}

// ValidateOptions checks that opts holds valid context, size-limit, algorithm,
// and identity settings, returning [*InvalidLineOptionsError] on failure.
func ValidateOptions(opts Options) error {
	_, err := resolveOptions(opts)
	return err
}

// HunkLineKind classifies an emitted line within a Hunk.
type HunkLineKind uint8

const (
	// HunkLineContext represents an unchanged context line (' ').
	HunkLineContext HunkLineKind = iota
	// HunkLineRemoved represents a line removed from the old input ('-').
	HunkLineRemoved
	// HunkLineAdded represents a line added from the new input ('+').
	HunkLineAdded
)

// HunkLine represents one displayed line inside a Hunk.
type HunkLine struct {
	Kind HunkLineKind
	// OldIndex is the 0-based index in OldLines for HunkLineRemoved and
	// HunkLineContext, or -1 for HunkLineAdded.
	OldIndex int
	// NewIndex is the 0-based index in NewLines for HunkLineAdded and
	// HunkLineContext, or -1 for HunkLineRemoved.
	NewIndex int
	// Line holds the line's original raw bytes and final-LF fact (taken from the
	// new side for HunkLineContext).
	Line Line
}

// EditRange represents one non-ignored or retained edit atom inside a Hunk.
type EditRange struct {
	Old     Range
	New     Range
	Ignored bool
}

// Hunk represents a grouped diff hunk with its 0-based OldRange and NewRange
// extents, optional function heading text, constituent EditRanges, and ordered
// HunkLines.
type Hunk struct {
	OldRange        Range
	NewRange        Range
	FunctionHeading string
	Edits           []EditRange
	Lines           []HunkLine
}

// OldHeaderRange returns the unified diff header coordinates (oldStart,
// oldCount), using 1-based start coordinates when oldCount > 0 and the 0-based
// boundary index when oldCount == 0.
func (h Hunk) OldHeaderRange() (start, count int) {
	if h.OldRange.Count == 0 {
		return h.OldRange.Start, 0
	}
	return h.OldRange.Start + 1, h.OldRange.Count
}

// NewHeaderRange returns the unified diff header coordinates (newStart,
// newCount), using 1-based start coordinates when newCount > 0 and the 0-based
// boundary index when newCount == 0.
func (h Hunk) NewHeaderRange() (start, count int) {
	if h.NewRange.Count == 0 {
		return h.NewRange.Start, 0
	}
	return h.NewRange.Start + 1, h.NewRange.Count
}

// Result holds the complete output of a Git line comparison.
type Result struct {
	OldLines     []Line
	NewLines     []Line
	Hunks        []Hunk
	AddedLines   int
	RemovedLines int
}

// CompareBytes compares oldBytes and newBytes under the line-comparison profile
// configured by opts.
func CompareBytes(ctx context.Context, oldBytes, newBytes []byte, opts Options) (Result, error) {
	if ctx == nil {
		panic("lines: nil context.Context in CompareBytes is misuse")
	}
	resolved, err := resolveOptions(opts)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	if int64(len(oldBytes)) > resolved.maxComparisonSize {
		return Result{}, &ComparisonTooLargeError{
			Side:  SideOld,
			Size:  int64(len(oldBytes)),
			Limit: resolved.maxComparisonSize,
		}
	}
	if int64(len(newBytes)) > resolved.maxComparisonSize {
		return Result{}, &ComparisonTooLargeError{
			Side:  SideNew,
			Size:  int64(len(newBytes)),
			Limit: resolved.maxComparisonSize,
		}
	}

	workOldBytes := oldBytes
	workNewBytes := newBytes
	trimmed := false
	if resolved.contextLines == 0 && !resolved.functionContext {
		workOldBytes, workNewBytes = TrimCommonTail(oldBytes, newBytes)
		trimmed = len(workOldBytes) != len(oldBytes) || len(workNewBytes) != len(newBytes)
	}

	workOld, workNew := SplitAndClassifyLines(workOldBytes, workNewBytes, resolved.identity)

	pairs, err := resolved.algorithm.Diff(ctx, workOld, workNew)
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return Result{}, &LineAlgorithmFailedError{
			Algorithm: AlgorithmName(resolved.algorithm),
			Cause:     err,
		}
	}
	if err := ValidatePartition(workOld, workNew, pairs); err != nil {
		return Result{}, err
	}

	rediffer, _ := resolved.algorithm.(MergedGroupRediffer)
	changedOld, changedNew := pairsToChangeVectors(len(workOld), len(workNew), pairs)
	if len(workOld) > 0 || len(workNew) > 0 {
		if err := compactBothSides(ctx, workOld, workNew, changedOld, changedNew, resolved.indentHeuristic, rediffer); err != nil {
			return Result{}, err
		}
	}

	hunks, added, removed, err := buildHunks(ctx, workOld, workNew, changedOld, changedNew, resolved)
	if err != nil {
		return Result{}, err
	}

	fullOld := workOld
	fullNew := workNew
	if trimmed {
		fullOld, fullNew = SplitAndClassifyLines(oldBytes, newBytes, resolved.identity)
		// Refresh embedded HunkLine.Line values so Class and classifyDigest match
		// Result.OldLines and Result.NewLines after re-classifying the full inputs.
		for hi := range hunks {
			for li := range hunks[hi].Lines {
				hl := &hunks[hi].Lines[li]
				if hl.Kind == HunkLineRemoved {
					hl.Line = fullOld[hl.OldIndex]
				} else {
					hl.Line = fullNew[hl.NewIndex]
				}
			}
		}
	}

	return Result{
		OldLines:     fullOld,
		NewLines:     fullNew,
		Hunks:        hunks,
		AddedLines:   added,
		RemovedLines: removed,
	}, nil
}

// GroupPartitionHunks groups a validated line partition over oldLines and
// newLines into Hunks with surrounding context, inter-hunk merging, ignorable
// edit suppression, function-context expansion, and backward function-heading
// search configured by opts.
//
// Options.MaxComparisonSize bounds raw byte inputs in CompareBytes;
// GroupPartitionHunks validates non-negativity via ValidateOptions without
// enforcing a byte-size limit on pre-split Line slices.
func GroupPartitionHunks(
	ctx context.Context,
	oldLines, newLines []Line,
	partition []RangePair,
	opts Options,
) ([]Hunk, int, int, error) {
	if ctx == nil {
		panic("lines: nil context.Context in GroupPartitionHunks is misuse")
	}
	resolved, err := resolveOptions(opts)
	if err != nil {
		return nil, 0, 0, err
	}
	var workOld, workNew []Line
	if opts.Identity != nil || opts.Whitespace.HasIdentityFlags() {
		workOld, workNew = cloneAndClassify(oldLines, newLines, resolved.identity)
	} else {
		workOld, workNew = ensureClassified(oldLines, newLines)
	}
	if err := ValidatePartition(workOld, workNew, partition); err != nil {
		return nil, 0, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	changedOld, changedNew := pairsToChangeVectors(len(workOld), len(workNew), partition)
	return buildHunks(ctx, workOld, workNew, changedOld, changedNew, resolved)
}

func buildHunks(
	ctx context.Context,
	old, new []Line,
	changedOld, changedNew []bool,
	resolved resolvedOptions,
) ([]Hunk, int, int, error) {
	edits := collectEditAtoms(changedOld, changedNew)
	if len(edits) > 0 {
		if resolved.whitespace&IgnoreBlankLines != 0 {
			markBlankEditsIgnorable(edits, old, new, resolved.whitespace)
		}
		if len(resolved.ignoreLines) > 0 {
			if err := markMatchedEditsIgnorable(ctx, edits, old, new, resolved.ignoreLines); err != nil {
				return nil, 0, 0, err
			}
		}
	}
	return buildHunkList(ctx, old, new, edits, resolved)
}

type editAtom struct {
	oldStart int
	newStart int
	oldCount int
	newCount int
	ignored  bool
}

func (e editAtom) oldEnd() int { return e.oldStart + e.oldCount }
func (e editAtom) newEnd() int { return e.newStart + e.newCount }

// collectEditAtoms scans 0-indexed old/new change slices forward and returns
// each contiguous edit atom in ascending line order.
func collectEditAtoms(changedOld, changedNew []bool) []editAtom {
	nOld, nNew := len(changedOld), len(changedNew)
	var edits []editAtom
	i, j := 0, 0
	for i < nOld || j < nNew {
		if (i < nOld && changedOld[i]) || (j < nNew && changedNew[j]) {
			s1, s2 := i, j
			for i < nOld && changedOld[i] {
				i++
			}
			for j < nNew && changedNew[j] {
				j++
			}
			edits = append(edits, editAtom{
				oldStart: s1,
				newStart: s2,
				oldCount: i - s1,
				newCount: j - s2,
			})
			continue
		}
		i++
		j++
	}
	return edits
}

func markBlankEditsIgnorable(edits []editAtom, old, new []Line, flags WhitespaceFlags) {
	for idx := range edits {
		e := &edits[idx]
		allBlank := true
		for k := 0; k < e.oldCount && allBlank; k++ {
			allBlank = IsBlankLine(old[e.oldStart+k].Raw, flags)
		}
		for k := 0; k < e.newCount && allBlank; k++ {
			allBlank = IsBlankLine(new[e.newStart+k].Raw, flags)
		}
		e.ignored = allBlank
	}
}

func markMatchedEditsIgnorable(ctx context.Context, edits []editAtom, old, new []Line, matchers []LineMatcher) error {
	matchesAny := func(lineIdx int, raw string) (bool, error) {
		for _, m := range matchers {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			ok, err := m.MatchLine(ctx, raw)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return false, &LineMatchingError{
					Role:      RoleIgnoreLines,
					LineIndex: lineIdx,
					Cause:     err,
				}
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	}

	for idx := range edits {
		e := &edits[idx]
		if e.ignored {
			continue
		}
		allMatched := true
		for k := 0; k < e.oldCount && allMatched; k++ {
			ok, err := matchesAny(e.oldStart+k, old[e.oldStart+k].Raw)
			if err != nil {
				return err
			}
			allMatched = ok
		}
		for k := 0; k < e.newCount && allMatched; k++ {
			ok, err := matchesAny(e.newStart+k, new[e.newStart+k].Raw)
			if err != nil {
				return err
			}
			allMatched = ok
		}
		e.ignored = allMatched
	}
	return nil
}

func saturatingAdd(a, b int) int {
	if b > 0 && a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// nextHunkSpan finds the next group of edit atoms [first..last] starting at or
// after startIdx that contains at least one non-ignorable edit, joining
// adjacent edits separated by at most 2*ctxLines + interHunk unchanged lines
// while suppressing standalone ignorable edits outside surrounding context.
func nextHunkSpan(edits []editAtom, startIdx int, ctxLines, interHunk int) (first, last int) {
	maxGap := saturatingAdd(saturatingAdd(ctxLines, ctxLines), interHunk)

	// Skip leading ignorable edits unless they sit within leading context
	// (< ctxLines unchanged lines) of a subsequent retained edit.
	first = startIdx
	for cur := first; cur < len(edits) && edits[cur].ignored; cur++ {
		next := cur + 1
		if next >= len(edits) || edits[next].oldStart-edits[cur].oldEnd() >= ctxLines {
			first = next
		}
	}
	if first >= len(edits) {
		return -1, -1
	}

	last = first
	pendingIgnoredAdded := 0
	for prev, cur := first, first+1; cur < len(edits); prev, cur = cur, cur+1 {
		gap := edits[cur].oldStart - edits[prev].oldEnd()
		if gap > maxGap {
			break
		}
		if gap < ctxLines {
			if !edits[cur].ignored || last == prev {
				last = cur
				pendingIgnoredAdded = 0
			} else {
				pendingIgnoredAdded += edits[cur].newCount
			}
			continue
		}
		if last != prev && edits[cur].oldStart+pendingIgnoredAdded-edits[last].oldEnd() > maxGap {
			break
		}
		if !edits[cur].ignored {
			last = cur
			pendingIgnoredAdded = 0
		} else {
			pendingIgnoredAdded += edits[cur].newCount
		}
	}
	return first, last
}

type hunkScanner struct {
	ctx      context.Context
	old      []Line
	new      []Line
	resolved resolvedOptions
}

func (s *hunkScanner) matchFuncHeading(recs []Line, idx int) (string, bool, error) {
	if s.resolved.funcname == nil {
		return "", false, nil
	}
	if err := s.ctx.Err(); err != nil {
		return "", false, err
	}
	heading, ok, err := s.resolved.funcname.FindFuncname(s.ctx, recs[idx].Raw)
	if err != nil {
		if s.ctx.Err() != nil {
			return "", false, s.ctx.Err()
		}
		return "", false, &LineMatchingError{
			Role:      RoleFuncname,
			LineIndex: idx,
			Cause:     err,
		}
	}
	if !ok {
		return "", false, nil
	}
	return FormatHeadingText(heading), true, nil
}

func (s *hunkScanner) findOldFuncHeading(start, stopExclusive int, needText bool) (int, string, error) {
	step := 1
	if start > stopExclusive {
		step = -1
	}
	for l := start; l != stopExclusive && l >= 0 && l < len(s.old); l += step {
		heading, ok, err := s.matchFuncHeading(s.old, l)
		if err != nil {
			return -1, "", err
		}
		if ok {
			if !needText {
				return l, "", nil
			}
			return l, heading, nil
		}
	}
	return -1, "", nil
}

// expandPreContext computes the hunk's start coordinates (oldStart, newStart)
// and may extend firstIdx backwards when function-context expansion overlaps
// earlier ignorable edits skipped by nextHunkSpan.
func (s *hunkScanner) expandPreContext(edits []editAtom, floorIdx, firstIdx int) (int, int, int, error) {
	for {
		s1 := max(edits[firstIdx].oldStart-s.resolved.contextLines, 0)
		s2 := max(edits[firstIdx].newStart-s.resolved.contextLines, 0)
		if !s.resolved.functionContext {
			return firstIdx, s1, s2, nil
		}

		anchorOld := edits[firstIdx].oldStart
		if anchorOld >= len(s.old) {
			// Pure insertion at EOF: if any inserted line itself starts a new
			// function, do not pull the previous function into pre-context.
			hasNewFunc := false
			for j := edits[firstIdx].newStart; j < len(s.new); j++ {
				_, ok, err := s.matchFuncHeading(s.new, j)
				if err != nil {
					return 0, 0, 0, err
				}
				if ok {
					hasNewFunc = true
					break
				}
			}
			if hasNewFunc {
				return firstIdx, s1, s2, nil
			}
			anchorOld = len(s.old) - 1
		}

		funcStart, _, err := s.findOldFuncHeading(anchorOld, -1, false)
		if err != nil {
			return 0, 0, 0, err
		}
		// Include immediately preceding non-blank attached lines (such as doc
		// comments or decorators) until a blank line or earlier heading.
		for funcStart > 0 && !IsWhitespaceOnlyLine(s.old[funcStart-1].Raw) {
			_, isHeading, err := s.matchFuncHeading(s.old, funcStart-1)
			if err != nil {
				return 0, 0, 0, err
			}
			if isHeading {
				break
			}
			funcStart--
		}
		if funcStart < 0 {
			funcStart = 0
		}
		if funcStart >= s1 {
			return firstIdx, s1, s2, nil
		}

		s2 = max(s2-(s1-funcStart), 0)
		s1 = funcStart

		// If expansion absorbed previously skipped edits before firstIdx,
		// include them and re-expand from the earlier edit.
		scan := floorIdx
		for scan < firstIdx && edits[scan].oldEnd() <= s1 && edits[scan].newEnd() <= s2 {
			scan++
		}
		if scan == firstIdx {
			return firstIdx, s1, s2, nil
		}
		firstIdx = scan
	}
}

// expandPostContext computes the hunk's end coordinates (oldEnd, newEnd) and
// absorbs subsequent edits belonging to the same function when FunctionContext
// is enabled.
func (s *hunkScanner) expandPostContext(edits []editAtom, lastIdx int) (int, int, int, error) {
	for {
		remOld := len(s.old) - edits[lastIdx].oldEnd()
		remNew := len(s.new) - edits[lastIdx].newEnd()
		postCtx := min(s.resolved.contextLines, min(remOld, remNew))
		e1 := edits[lastIdx].oldEnd() + postCtx
		e2 := edits[lastIdx].newEnd() + postCtx

		if !s.resolved.functionContext {
			return lastIdx, e1, e2, nil
		}

		funcEnd, _, err := s.findOldFuncHeading(edits[lastIdx].oldEnd(), len(s.old), false)
		if err != nil {
			return 0, 0, 0, err
		}
		for funcEnd > 0 && IsWhitespaceOnlyLine(s.old[funcEnd-1].Raw) {
			funcEnd--
		}
		if funcEnd < 0 {
			funcEnd = len(s.old)
		}
		if funcEnd > e1 {
			e2 = min(e2+(funcEnd-e1), len(s.new))
			e1 = funcEnd
		}

		if lastIdx+1 >= len(edits) {
			return lastIdx, e1, e2, nil
		}
		nextOld := min(edits[lastIdx+1].oldStart, len(s.old)-1)
		overlaps := nextOld-s.resolved.contextLines <= e1
		if !overlaps {
			between, _, err := s.findOldFuncHeading(nextOld, e1, false)
			if err != nil {
				return 0, 0, 0, err
			}
			overlaps = between < 0
		}
		if !overlaps {
			return lastIdx, e1, e2, nil
		}
		lastIdx++
	}
}

func buildHunkList(ctx context.Context, old, new []Line, edits []editAtom, resolved resolvedOptions) ([]Hunk, int, int, error) {
	if len(edits) == 0 {
		return nil, 0, 0, nil
	}

	scanner := hunkScanner{
		ctx:      ctx,
		old:      old,
		new:      new,
		resolved: resolved,
	}

	hunks := make([]Hunk, 0, min(len(edits), 64))
	totalAdded := 0
	totalRemoved := 0
	lastHeadingLine := -1
	cachedHeading := ""

	for cursor := 0; cursor < len(edits); {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}
		firstIdx, lastIdx := nextHunkSpan(edits, cursor, resolved.contextLines, resolved.interHunkContext)
		if firstIdx < 0 {
			break
		}

		var s1, s2, e1, e2 int
		var err error
		firstIdx, s1, s2, err = scanner.expandPreContext(edits, cursor, firstIdx)
		if err != nil {
			return nil, 0, 0, err
		}
		lastIdx, e1, e2, err = scanner.expandPostContext(edits, lastIdx)
		if err != nil {
			return nil, 0, 0, err
		}

		if resolved.emitFuncnames {
			foundIdx, heading, err := scanner.findOldFuncHeading(s1-1, lastHeadingLine, true)
			if err != nil {
				return nil, 0, 0, err
			}
			if foundIdx >= 0 {
				cachedHeading = heading
			}
			lastHeadingLine = s1 - 1
		}

		hunkRemoved := 0
		for i := firstIdx; i <= lastIdx; i++ {
			hunkRemoved += edits[i].oldCount
		}
		hunkLines := make([]HunkLine, 0, max(e2-s2, 0)+hunkRemoved)
		hunkEdits := make([]EditRange, 0, lastIdx-firstIdx+1)

		// Leading context lines (taken from the new side).
		for oIdx, nIdx := s1, s2; nIdx < edits[firstIdx].newStart; oIdx, nIdx = oIdx+1, nIdx+1 {
			hunkLines = append(hunkLines, HunkLine{
				Kind:     HunkLineContext,
				OldIndex: oIdx,
				NewIndex: nIdx,
				Line:     new[nIdx],
			})
		}

		curOld := edits[firstIdx].oldStart
		curNew := edits[firstIdx].newStart
		for i := firstIdx; i <= lastIdx; i++ {
			atom := edits[i]
			for curOld < atom.oldStart && curNew < atom.newStart {
				hunkLines = append(hunkLines, HunkLine{
					Kind:     HunkLineContext,
					OldIndex: curOld,
					NewIndex: curNew,
					Line:     new[curNew],
				})
				curOld++
				curNew++
			}

			hunkEdits = append(hunkEdits, EditRange{
				Old:     Range{Start: atom.oldStart, Count: atom.oldCount},
				New:     Range{Start: atom.newStart, Count: atom.newCount},
				Ignored: atom.ignored,
			})

			for oIdx := atom.oldStart; oIdx < atom.oldEnd(); oIdx++ {
				hunkLines = append(hunkLines, HunkLine{
					Kind:     HunkLineRemoved,
					OldIndex: oIdx,
					NewIndex: -1,
					Line:     old[oIdx],
				})
				totalRemoved++
			}
			for nIdx := atom.newStart; nIdx < atom.newEnd(); nIdx++ {
				hunkLines = append(hunkLines, HunkLine{
					Kind:     HunkLineAdded,
					OldIndex: -1,
					NewIndex: nIdx,
					Line:     new[nIdx],
				})
				totalAdded++
			}

			curOld = atom.oldEnd()
			curNew = atom.newEnd()
		}

		// Trailing context lines (taken from the new side).
		for oIdx, nIdx := edits[lastIdx].oldEnd(), edits[lastIdx].newEnd(); nIdx < e2; oIdx, nIdx = oIdx+1, nIdx+1 {
			hunkLines = append(hunkLines, HunkLine{
				Kind:     HunkLineContext,
				OldIndex: oIdx,
				NewIndex: nIdx,
				Line:     new[nIdx],
			})
		}

		hunks = append(hunks, Hunk{
			OldRange:        Range{Start: s1, Count: e1 - s1},
			NewRange:        Range{Start: s2, Count: e2 - s2},
			FunctionHeading: cachedHeading,
			Edits:           hunkEdits,
			Lines:           hunkLines,
		})

		cursor = lastIdx + 1
	}

	return hunks, totalAdded, totalRemoved, nil
}
