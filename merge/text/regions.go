package text

import (
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/diff/lines"
)

// RegionKind classifies one three-way [Region] produced by combining the
// base-to-ours and base-to-theirs edit scripts.
type RegionKind uint8

const (
	// RegionUnchanged indicates lines untouched by selected changes (copied from ours).
	RegionUnchanged RegionKind = 0
	// RegionOurs indicates a one-sided edit from ours.
	RegionOurs RegionKind = 1
	// RegionTheirs indicates a one-sided edit from theirs.
	RegionTheirs RegionKind = 2
	// RegionEqual indicates an edit where both sides produced identity-equal lines (copied from ours).
	RegionEqual RegionKind = 3
	// RegionConflict indicates a conflicting edit requiring resolution or conflict presentation.
	RegionConflict RegionKind = 4
)

// Valid reports whether k is a defined [RegionKind].
func (k RegionKind) Valid() bool {
	return k <= RegionConflict
}

// String returns the canonical name of k.
func (k RegionKind) String() string {
	switch k {
	case RegionUnchanged:
		return "unchanged"
	case RegionOurs:
		return "ours"
	case RegionTheirs:
		return "theirs"
	case RegionEqual:
		return "equal"
	case RegionConflict:
		return "conflict"
	default:
		return fmt.Sprintf("RegionKind(%d)", uint8(k))
	}
}

// Region represents a single portion of the combined three-way edits with
// zero-based half-open line ranges in base, ours, and theirs.
type Region struct {
	Kind   RegionKind
	Base   lines.Range
	Ours   lines.Range
	Theirs lines.Range
}

// RegionRequest carries the tokenized inputs and compacted base-to-side
// partitions passed to a [RegionPolicy].
type RegionRequest struct {
	Path            string
	Inner           bool
	Depth           int
	BaseLines       []lines.Line
	OursLines       []lines.Line
	TheirsLines     []lines.Line
	OursChanges     []lines.RangePair
	TheirsChanges   []lines.RangePair
	Identity        lines.IdentityRule
	Algorithm       lines.Algorithm
	IndentHeuristic bool
	Profile         Profile
	Style           ConflictStyle
}

// RegionPolicy combines base-to-ours and base-to-theirs line-diff partitions
// into an ordered cover of [Region] values.
type RegionPolicy interface {
	CombineRegions(ctx context.Context, req RegionRequest) ([]Region, error)
}

// RegionPolicyFunc adapts an ordinary function to [RegionPolicy].
type RegionPolicyFunc func(ctx context.Context, req RegionRequest) ([]Region, error)

// CombineRegions invokes f(ctx, req), or fails with [ErrInvalidMergeOptions]
// when f is nil.
func (f RegionPolicyFunc) CombineRegions(ctx context.Context, req RegionRequest) ([]Region, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in RegionPolicyFunc.CombineRegions is misuse")
	}
	if f == nil {
		return nil, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "RegionPolicy",
			Reason: "nil RegionPolicyFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

type gitRegionPolicy struct{}

// DefaultRegionPolicy returns Git's three-way diff-script combination and
// refinement policy.
func DefaultRegionPolicy() RegionPolicy {
	return gitRegionPolicy{}
}

type editKind uint8

const (
	blockConflict editKind = iota
	blockOurs
	blockTheirs
	blockEqual
)

type mergedBlock struct {
	kind   editKind
	Base   lines.Range
	Ours   lines.Range
	Theirs lines.Range
}

func hasUnmatchedPair(pairs []lines.RangePair) bool {
	for i := range pairs {
		if !pairs[i].Matched {
			return true
		}
	}
	return false
}

func extractUnmatchedPairs(pairs []lines.RangePair) []lines.RangePair {
	count := 0
	var prevOldEnd, prevNewEnd int
	hasPrev := false
	for i := range pairs {
		p := pairs[i]
		if !p.Matched {
			if hasPrev && prevOldEnd == p.Old.Start && prevNewEnd == p.New.Start {
				prevOldEnd += p.Old.Count
				prevNewEnd += p.New.Count
			} else {
				count++
				prevOldEnd = p.Old.End()
				prevNewEnd = p.New.End()
				hasPrev = true
			}
		}
	}
	if count == 0 {
		return nil
	}
	out := make([]lines.RangePair, 0, count)
	for _, p := range pairs {
		if !p.Matched {
			if len(out) > 0 &&
				out[len(out)-1].Old.End() == p.Old.Start &&
				out[len(out)-1].New.End() == p.New.Start {
				out[len(out)-1].Old.Count += p.Old.Count
				out[len(out)-1].New.Count += p.New.Count
			} else {
				out = append(out, p)
			}
		}
	}
	return out
}

func postimageLinesEqual(a, b []lines.Line, rule lines.IdentityRule) bool {
	if len(a) != len(b) {
		return false
	}
	if rule == nil {
		rule = lines.ExactIdentity()
	}
	for i := range a {
		if !rule.Equal(a[i].Raw, b[i].Raw) {
			return false
		}
	}
	return true
}

func validateRegionPartition(oldLines, newLines []lines.Line, pairs []lines.RangePair, rule lines.IdentityRule) error {
	oldLen := len(oldLines)
	newLen := len(newLines)
	for i, p := range pairs {
		if !rangeInBounds(p.Old, oldLen) {
			return &lines.InvalidAlgorithmAnswerError{
				Rule:      lines.RuleBounds,
				PairIndex: i,
				Detail:    fmt.Sprintf("old range [%d, +%d) out of bounds for length %d", p.Old.Start, p.Old.Count, oldLen),
			}
		}
		if !rangeInBounds(p.New, newLen) {
			return &lines.InvalidAlgorithmAnswerError{
				Rule:      lines.RuleBounds,
				PairIndex: i,
				Detail:    fmt.Sprintf("new range [%d, +%d) out of bounds for length %d", p.New.Start, p.New.Count, newLen),
			}
		}
		if p.Old.Count == 0 && p.New.Count == 0 {
			return &lines.InvalidAlgorithmAnswerError{
				Rule:      lines.RuleBounds,
				PairIndex: i,
				Detail:    "range pair is empty on both old and new sides",
			}
		}
	}
	oldHigh, newHigh := 0, 0
	for i, p := range pairs {
		if p.Old.Start < oldHigh || p.New.Start < newHigh {
			return &lines.InvalidAlgorithmAnswerError{
				Rule:      lines.RuleOrder,
				PairIndex: i,
				Detail:    "partition range moves backwards",
			}
		}
		oldHigh = p.Old.End()
		newHigh = p.New.End()
	}
	for i, p := range pairs {
		if !p.Matched {
			continue
		}
		if p.Old.Count <= 0 || p.New.Count <= 0 || p.Old.Count != p.New.Count {
			return &lines.InvalidAlgorithmAnswerError{
				Rule:      lines.RuleEquality,
				PairIndex: i,
				Detail:    fmt.Sprintf("matched pair has unequal or non-positive lengths (%d vs %d)", p.Old.Count, p.New.Count),
			}
		}
		for k := 0; k < p.Old.Count; k++ {
			if !rule.Equal(oldLines[p.Old.Start+k].Raw, newLines[p.New.Start+k].Raw) {
				return &lines.InvalidAlgorithmAnswerError{
					Rule:      lines.RuleEquality,
					PairIndex: i,
					Detail:    fmt.Sprintf("matched pair differs at offset %d", k),
				}
			}
		}
	}
	expectedOld, expectedNew := 0, 0
	for i, p := range pairs {
		if p.Old.Start != expectedOld || p.New.Start != expectedNew {
			return &lines.InvalidAlgorithmAnswerError{
				Rule:      lines.RuleCoverage,
				PairIndex: i,
				Detail:    fmt.Sprintf("coverage gap before pair %d", i),
			}
		}
		expectedOld = p.Old.End()
		expectedNew = p.New.End()
	}
	if expectedOld != oldLen || expectedNew != newLen {
		return &lines.InvalidAlgorithmAnswerError{
			Rule:      lines.RuleCoverage,
			PairIndex: len(pairs),
			Detail:    fmt.Sprintf("trailing lines uncovered: covered (%d, %d) of (%d, %d)", expectedOld, expectedNew, oldLen, newLen),
		}
	}
	return nil
}

func (gitRegionPolicy) CombineRegions(ctx context.Context, req RegionRequest) ([]Region, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in DefaultRegionPolicy.CombineRegions is misuse")
	}
	if !req.Profile.Valid() {
		return nil, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Profile",
			Value:  req.Profile.String(),
			Reason: "profile must be standalone or tree",
		}
	}
	if !req.Style.Valid() {
		return nil, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Style",
			Value:  req.Style.String(),
			Reason: "conflict style must be merge, diff3, or zdiff3",
		}
	}
	if req.Style == StyleMerge {
		if req.Algorithm == nil {
			return nil, &InvalidMergeOptionsError{
				Path:   req.Path,
				Option: "Algorithm",
				Reason: "line diff algorithm must not be nil for StyleMerge",
			}
		}
		if fn, ok := req.Algorithm.(lines.AlgorithmFunc); ok && fn == nil {
			return nil, &InvalidMergeOptionsError{
				Path:   req.Path,
				Option: "Algorithm",
				Reason: "nil AlgorithmFunc",
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	rule := req.Identity
	if rule == nil {
		rule = lines.ExactIdentity()
	}

	if err := validateRegionPartition(req.BaseLines, req.OursLines, req.OursChanges, rule); err != nil {
		return nil, err
	}
	if err := validateRegionPartition(req.BaseLines, req.TheirsLines, req.TheirsChanges, rule); err != nil {
		return nil, err
	}

	oursEdits := extractUnmatchedPairs(req.OursChanges)
	theirsEdits := extractUnmatchedPairs(req.TheirsChanges)

	baseLen := len(req.BaseLines)
	oursLen := len(req.OursLines)
	theirsLen := len(req.TheirsLines)

	blocks, err := combineEditScripts(
		ctx,
		baseLen, oursLen, theirsLen,
		req.OursLines, req.TheirsLines,
		oursEdits, theirsEdits,
		rule,
	)
	if err != nil {
		return nil, err
	}

	switch req.Style {
	case StyleZDiff3:
		trimZDiff3Conflicts(blocks, req.OursLines, req.TheirsLines, rule)
	case StyleMerge:
		blocks, err = refineMergeConflicts(ctx, blocks, req.OursLines, req.TheirsLines, req.Algorithm, rule, req.IndentHeuristic)
		if err != nil {
			return nil, err
		}
		blocks = coalesceTrivialGaps(blocks, req.OursLines, req.Profile)
	case StyleDiff3:
		// Combined regions without internal refinement or gap coalescing.
	}

	return buildRegionCover(baseLen, oursLen, theirsLen, blocks), nil
}

// combineEditScripts merges two validated unmatched base-to-side edit scripts
// into an ordered sequence of strictly separated blocks. Touching or
// overlapping base edits across the two sides are grouped into their maximal
// connected component so adjacent blocks remain separated by at least one
// untouched base line on every side.
func combineEditScripts(
	ctx context.Context,
	baseLen, oursLen, theirsLen int,
	oursLines, theirsLines []lines.Line,
	oursEdits, theirsEdits []lines.RangePair,
	rule lines.IdentityRule,
) ([]mergedBlock, error) {
	blocks := make([]mergedBlock, 0, len(oursEdits)+len(theirsEdits))
	oi, ti := 0, 0
	for oi < len(oursEdits) && ti < len(theirsEdits) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		o := oursEdits[oi]
		t := theirsEdits[ti]

		if o.Old.End() < t.Old.Start {
			theirsStart := o.Old.Start + (t.New.Start - t.Old.Start)
			blocks = append(blocks, mergedBlock{
				kind:   blockOurs,
				Base:   o.Old,
				Ours:   o.New,
				Theirs: lines.Range{Start: theirsStart, Count: o.Old.Count},
			})
			oi++
			continue
		}
		if t.Old.End() < o.Old.Start {
			oursStart := t.Old.Start + (o.New.Start - o.Old.Start)
			blocks = append(blocks, mergedBlock{
				kind:   blockTheirs,
				Base:   t.Old,
				Ours:   lines.Range{Start: oursStart, Count: t.Old.Count},
				Theirs: t.New,
			})
			ti++
			continue
		}

		oFirst, oLast := oi, oi
		tFirst, tLast := ti, ti
		baseStart := min(o.Old.Start, t.Old.Start)
		baseEnd := max(o.Old.End(), t.Old.End())
		for {
			expanded := false
			for oLast+1 < len(oursEdits) && oursEdits[oLast+1].Old.Start <= baseEnd {
				oLast++
				baseEnd = max(baseEnd, oursEdits[oLast].Old.End())
				expanded = true
			}
			for tLast+1 < len(theirsEdits) && theirsEdits[tLast+1].Old.Start <= baseEnd {
				tLast++
				baseEnd = max(baseEnd, theirsEdits[tLast].Old.End())
				expanded = true
			}
			if !expanded {
				break
			}
		}

		oLead := oursEdits[oFirst].Old.Start - baseStart
		oTrail := baseEnd - oursEdits[oLast].Old.End()
		oursStart := oursEdits[oFirst].New.Start - oLead
		oursEnd := oursEdits[oLast].New.End() + oTrail

		tLead := theirsEdits[tFirst].Old.Start - baseStart
		tTrail := baseEnd - theirsEdits[tLast].Old.End()
		theirsStart := theirsEdits[tFirst].New.Start - tLead
		theirsEnd := theirsEdits[tLast].New.End() + tTrail

		kind := blockConflict
		if oFirst == oLast && tFirst == tLast && o.Old == t.Old &&
			postimageLinesEqual(oursLines[oursStart:oursEnd], theirsLines[theirsStart:theirsEnd], rule) {
			kind = blockEqual
		}
		blocks = append(blocks, mergedBlock{
			kind:   kind,
			Base:   lines.Range{Start: baseStart, Count: baseEnd - baseStart},
			Ours:   lines.Range{Start: oursStart, Count: oursEnd - oursStart},
			Theirs: lines.Range{Start: theirsStart, Count: theirsEnd - theirsStart},
		})
		oi = oLast + 1
		ti = tLast + 1
	}

	for ; oi < len(oursEdits); oi++ {
		o := oursEdits[oi]
		theirsStart := o.Old.Start + (theirsLen - baseLen)
		blocks = append(blocks, mergedBlock{
			kind:   blockOurs,
			Base:   o.Old,
			Ours:   o.New,
			Theirs: lines.Range{Start: theirsStart, Count: o.Old.Count},
		})
	}
	for ; ti < len(theirsEdits); ti++ {
		t := theirsEdits[ti]
		oursStart := t.Old.Start + (oursLen - baseLen)
		blocks = append(blocks, mergedBlock{
			kind:   blockTheirs,
			Base:   t.Old,
			Ours:   lines.Range{Start: oursStart, Count: t.Old.Count},
			Theirs: t.New,
		})
	}
	return blocks, nil
}

func buildRegionCover(
	baseLen, oursLen, theirsLen int,
	blocks []mergedBlock,
) []Region {
	if len(blocks) == 0 {
		if baseLen == 0 && oursLen == 0 && theirsLen == 0 {
			return nil
		}
		return []Region{{
			Kind:   RegionUnchanged,
			Base:   lines.Range{Start: 0, Count: baseLen},
			Ours:   lines.Range{Start: 0, Count: oursLen},
			Theirs: lines.Range{Start: 0, Count: theirsLen},
		}}
	}

	out := make([]Region, 0, 2*len(blocks)+1)
	curBase, curOurs, curTheirs := 0, 0, 0
	for _, blk := range blocks {
		if blk.Ours.Start > curOurs {
			gapCount := blk.Ours.Start - curOurs
			baseStart := curBase
			baseCount := blk.Base.Start - curBase
			if baseCount < 0 {
				// Refined sub-conflicts share the containing base provenance envelope.
				baseStart = blk.Base.Start
				baseCount = blk.Base.Count
			}
			theirsStart := curTheirs
			theirsCount := max(0, blk.Theirs.Start-curTheirs)
			out = append(out, Region{
				Kind:   RegionUnchanged,
				Base:   lines.Range{Start: baseStart, Count: baseCount},
				Ours:   lines.Range{Start: curOurs, Count: gapCount},
				Theirs: lines.Range{Start: theirsStart, Count: theirsCount},
			})
		}

		var kind RegionKind
		switch blk.kind {
		case blockOurs:
			kind = RegionOurs
		case blockTheirs:
			kind = RegionTheirs
		case blockEqual:
			kind = RegionEqual
		default:
			kind = RegionConflict
		}
		out = append(out, Region{
			Kind:   kind,
			Base:   blk.Base,
			Ours:   blk.Ours,
			Theirs: blk.Theirs,
		})
		curBase = max(curBase, blk.Base.End())
		curOurs = blk.Ours.End()
		curTheirs = blk.Theirs.End()
	}
	if curOurs < oursLen {
		gapCount := oursLen - curOurs
		baseCount := max(0, baseLen-curBase)
		theirsCount := max(0, theirsLen-curTheirs)
		out = append(out, Region{
			Kind:   RegionUnchanged,
			Base:   lines.Range{Start: curBase, Count: baseCount},
			Ours:   lines.Range{Start: curOurs, Count: gapCount},
			Theirs: lines.Range{Start: curTheirs, Count: theirsCount},
		})
	}
	return out
}

func rangeInBounds(r lines.Range, total int) bool {
	return r.Start >= 0 && r.Count >= 0 && r.Start <= total && r.Count <= total-r.Start
}

// ValidateRegions validates a [RegionPolicy] answer against input line counts
// and contiguous non-overlapping Ours coverage.
func ValidateRegions(baseLen, oursLen, theirsLen int, regions []Region, path string) error {
	return validateRegionsWithSeam("RegionPolicy", baseLen, oursLen, theirsLen, regions, path)
}

func validateRegionStep(seamName string, baseLen, oursLen, theirsLen, i int, r Region, path string, expectedOurs, prevTheirsEnd *int) error {
	if !r.Kind.Valid() {
		return &InvalidSeamAnswerError{
			Role:        SeamRegionPolicy,
			Seam:        seamName,
			Path:        path,
			RegionIndex: i,
			HasRegion:   true,
			Answer:      r.Kind.String(),
			Rule:        "kind",
			Detail:      "unknown region kind",
		}
	}
	if !rangeInBounds(r.Base, baseLen) || !rangeInBounds(r.Ours, oursLen) || !rangeInBounds(r.Theirs, theirsLen) {
		ans := fmt.Sprintf("base=%+v ours=%+v theirs=%+v", r.Base, r.Ours, r.Theirs)
		return &InvalidSeamAnswerError{
			Role:        SeamRegionPolicy,
			Seam:        seamName,
			Path:        path,
			RegionIndex: i,
			HasRegion:   true,
			Answer:      ans,
			Rule:        "bounds",
			Detail:      fmt.Sprintf("region ranges %s exceed (%d, %d, %d)", ans, baseLen, oursLen, theirsLen),
		}
	}
	if r.Ours.Start < *expectedOurs || r.Theirs.Start < *prevTheirsEnd {
		ans := fmt.Sprintf("ours=%+v theirs=%+v", r.Ours, r.Theirs)
		return &InvalidSeamAnswerError{
			Role:        SeamRegionPolicy,
			Seam:        seamName,
			Path:        path,
			RegionIndex: i,
			HasRegion:   true,
			Answer:      ans,
			Rule:        "order",
			Detail:      "region postimage ranges move backwards or overlap",
		}
	}
	if r.Ours.Start != *expectedOurs {
		return &InvalidSeamAnswerError{
			Role:        SeamRegionPolicy,
			Seam:        seamName,
			Path:        path,
			RegionIndex: i,
			HasRegion:   true,
			Answer:      fmt.Sprintf("ours.Start=%d", r.Ours.Start),
			Rule:        "coverage",
			Detail:      fmt.Sprintf("ours coverage gap before region %d: expected %d, got %d", i, *expectedOurs, r.Ours.Start),
		}
	}
	*expectedOurs = r.Ours.End()
	*prevTheirsEnd = r.Theirs.End()
	return nil
}

func validateRegionsTail(seamName string, oursLen, regionCount, expectedOurs int, path string) error {
	if expectedOurs != oursLen {
		return &InvalidSeamAnswerError{
			Role:        SeamRegionPolicy,
			Seam:        seamName,
			Path:        path,
			RegionIndex: regionCount,
			HasRegion:   true,
			Answer:      fmt.Sprintf("covered=%d,total=%d", expectedOurs, oursLen),
			Rule:        "coverage",
			Detail:      fmt.Sprintf("ours suffix uncovered: covered %d of %d lines", expectedOurs, oursLen),
		}
	}
	return nil
}

func validateRegionsWithSeam(seamName string, baseLen, oursLen, theirsLen int, regions []Region, path string) error {
	expectedOurs := 0
	prevTheirsEnd := 0
	for i, r := range regions {
		if err := validateRegionStep(seamName, baseLen, oursLen, theirsLen, i, r, path, &expectedOurs, &prevTheirsEnd); err != nil {
			return err
		}
	}
	return validateRegionsTail(seamName, oursLen, len(regions), expectedOurs, path)
}

func validateAnalyzedRegions(seamName string, baseLen, oursLen, theirsLen int, regions []AnalyzedRegion, path string) error {
	expectedOurs := 0
	prevTheirsEnd := 0
	for i := range regions {
		if err := validateRegionStep(seamName, baseLen, oursLen, theirsLen, i, regions[i].Region, path, &expectedOurs, &prevTheirsEnd); err != nil {
			return err
		}
	}
	return validateRegionsTail(seamName, oursLen, len(regions), expectedOurs, path)
}

func validateSingleRegionBounds(role SeamRole, seamName, path string, regionIdx int, reg Region, baseLen, oursLen, theirsLen int) error {
	if !reg.Kind.Valid() {
		return &InvalidSeamAnswerError{
			Role:        role,
			Seam:        seamName,
			Path:        path,
			RegionIndex: regionIdx,
			HasRegion:   true,
			Answer:      reg.Kind.String(),
			Rule:        "kind",
			Detail:      "unknown region kind",
		}
	}
	if !rangeInBounds(reg.Base, baseLen) || !rangeInBounds(reg.Ours, oursLen) || !rangeInBounds(reg.Theirs, theirsLen) {
		ans := fmt.Sprintf("base=%+v ours=%+v theirs=%+v", reg.Base, reg.Ours, reg.Theirs)
		return &InvalidSeamAnswerError{
			Role:        role,
			Seam:        seamName,
			Path:        path,
			RegionIndex: regionIdx,
			HasRegion:   true,
			Answer:      ans,
			Rule:        "bounds",
			Detail:      fmt.Sprintf("region ranges %s exceed (%d, %d, %d)", ans, baseLen, oursLen, theirsLen),
		}
	}
	return nil
}

func runCompactedLineDiff(
	ctx context.Context,
	oldLines, newLines []lines.Line,
	alg lines.Algorithm,
	rule lines.IdentityRule,
	indentHeuristic bool,
) ([]lines.RangePair, error) {
	oldCopy := make([]lines.Line, len(oldLines))
	copy(oldCopy, oldLines)
	newCopy := make([]lines.Line, len(newLines))
	copy(newCopy, newLines)
	lines.ClassifyLines(oldCopy, newCopy, rule)

	rawPairs, err := alg.Diff(ctx, oldCopy, newCopy)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, lines.ErrInvalidAlgorithmAnswer) || errors.Is(err, lines.ErrLineAlgorithmFailed) {
			return nil, err
		}
		return nil, &lines.LineAlgorithmFailedError{
			Algorithm: lines.AlgorithmName(alg),
			Cause:     err,
		}
	}
	if err := lines.ValidatePartition(oldCopy, newCopy, rawPairs); err != nil {
		return nil, err
	}
	rediffer, _ := alg.(lines.MergedGroupRediffer)
	return lines.CompactChanges(ctx, oldCopy, newCopy, rawPairs, indentHeuristic, rediffer)
}
