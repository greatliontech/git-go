package blame

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/revision"
)

const (
	ignoredMinAlignSimilarity    = 0.35
	ignoredMinFallbackSimilarity = 0.65
	ignoredMinFallbackNormBytes  = 4
	ignoredSplitRepeatWeight     = 0.85
	ignoredFullDPMaxCells        = 65536
	ignoredMinDPBand             = 32
	ignoredFallbackScanRadius    = 1000
)

// IgnoredLineRequest describes one changed diff hunk in an ignored revision
// whose target lines are being aligned back to parent lines.
//
// ParentLines and TargetLines hold read-only raw file lines (including trailing
// line terminators when present) and must not be modified by implementations.
type IgnoredLineRequest struct {
	ParentLines [][]byte
	TargetLines [][]byte
	ParentStart int
	ParentCount int
	TargetStart int
	TargetCount int
}

// IgnoredLineMatcher maps each changed target line in
// [req.TargetStart, req.TargetStart+req.TargetCount) to a zero-based line index
// in req.ParentLines, or a negative value when no parent line plausibly
// corresponds (marking the line unblamable).
//
// Returning nil or a slice shorter than req.TargetCount marks omitted lines as
// unblamable; indices outside [0, len(req.ParentLines)) are treated as
// unblamable. Implementations must treat req.ParentLines and req.TargetLines as
// read-only.
type IgnoredLineMatcher interface {
	MatchIgnoredLines(req IgnoredLineRequest) []int
}

// IgnoredLineMatcherFunc adapts a function to [IgnoredLineMatcher].
type IgnoredLineMatcherFunc func(req IgnoredLineRequest) []int

// MatchIgnoredLines invokes f(req), returning nil when f is nil.
func (f IgnoredLineMatcherFunc) MatchIgnoredLines(req IgnoredLineRequest) []int {
	if f == nil {
		return nil
	}
	return f(req)
}

// DefaultIgnoredLineMatcher returns the built-in ignored-revision line matcher
// using normalized character n-gram Dice similarity and banded monotonic
// dynamic programming within each changed hunk, followed by a high-confidence
// nearest-line fallback across the parent file.
func DefaultIgnoredLineMatcher() IgnoredLineMatcher {
	return IgnoredLineMatcherFunc(matchIgnoredLinesDefault)
}

// ParseParentOverrides parses newline-delimited "<commit-hex>[ <parent-hex>...]"
// parent-override records in format (skipping blank lines and '#'-prefixed
// comment lines, with later records replacing earlier records for the same
// commit) into a map composable with [github.com/greatliontech/git-go/object/shallow.WithParentOverrides].
func ParseParentOverrides(data []byte, format object.Format) (map[object.ID][]object.ID, error) {
	if !format.Valid() {
		return nil, &InvalidOptionsError{
			Option: "Format",
			Value:  format.String(),
			Reason: "invalid object format",
			Cause:  &object.InvalidIDError{Format: format},
		}
	}
	if len(data) == 0 {
		return nil, nil
	}

	hexLen := format.HexSize()
	rawLines := splitRawTextLines(string(data))
	out := make(map[object.ID][]object.ID)

	for _, rawLine := range rawLines {
		line := trimRightGitSpace(rawLine)
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		if len(line) < hexLen {
			return nil, &InvalidOptionsError{
				Option: "ParentOverrides",
				Value:  line,
				Reason: "malformed parent-override line",
			}
		}
		commitID, ok := parseNonNullHexID(format, line[:hexLen])
		if !ok {
			return nil, &InvalidOptionsError{
				Option: "ParentOverrides",
				Value:  line,
				Reason: "invalid commit ID in parent-override line",
			}
		}
		pos := hexLen
		var parents []object.ID
		for pos < len(line) {
			if !lines.IsGitSpace(line[pos]) {
				return nil, &InvalidOptionsError{
					Option: "ParentOverrides",
					Value:  line,
					Reason: "expected single whitespace separator between object IDs",
				}
			}
			pos++
			if len(line)-pos < hexLen {
				return nil, &InvalidOptionsError{
					Option: "ParentOverrides",
					Value:  line,
					Reason: "malformed parent ID in parent-override line",
				}
			}
			pid, ok := parseNonNullHexID(format, line[pos:pos+hexLen])
			if !ok {
				return nil, &InvalidOptionsError{
					Option: "ParentOverrides",
					Value:  line,
					Reason: "invalid parent ID in parent-override line",
				}
			}
			parents = append(parents, pid)
			pos += hexLen
		}
		out[commitID] = parents
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ParseIgnoreRevs parses newline-delimited ignored-revision object IDs using
// skip-list grammar (stripping '#'-introduced comments and surrounding
// whitespace and skipping blank lines). Malformed hex tokens fail with
// [*InvalidOptionsError]. Null object IDs and, when objs is non-nil, valid hex
// IDs whose objects are absent, promised, or peel to a non-commit object under
// [promisor.WithoutFetch] are skipped without error. Returned IDs are
// deduplicated in first-seen order.
func ParseIgnoreRevs(ctx context.Context, objs object.Reader, format object.Format, data []byte) ([]object.ID, error) {
	assertContext(ctx)
	if !format.Valid() {
		return nil, &InvalidOptionsError{
			Option: "Format",
			Value:  format.String(),
			Reason: "invalid object format",
			Cause:  &object.InvalidIDError{Format: format},
		}
	}
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format() != object.FormatUnset {
			if !f.Format().Valid() {
				return nil, &InvalidOptionsError{
					Option: "Objects",
					Value:  f.Format().String(),
					Reason: "invalid object store hash format",
					Cause:  &object.InvalidIDError{Format: f.Format()},
				}
			}
			if f.Format() != format {
				return nil, &InvalidOptionsError{
					Option: "Format",
					Value:  format.String(),
					Reason: "format does not match object store format",
					Cause:  &object.FormatMismatchError{Expected: f.Format(), Actual: format},
				}
			}
		}
	}

	hexLen := format.HexSize()
	rawLines := splitRawTextLines(string(data))
	parsedIDs := make([]object.ID, 0, len(rawLines))
	for _, rawLine := range rawLines {
		line := rawLine
		if hashIdx := strings.IndexByte(line, '#'); hashIdx >= 0 {
			line = line[:hashIdx]
		}
		line = trimGitSpace(line)
		if line == "" {
			continue
		}
		if len(line) != hexLen {
			return nil, &InvalidOptionsError{
				Option: "IgnoreRevs",
				Value:  line,
				Reason: "invalid object ID in ignore-revs list",
			}
		}
		id, err := object.ParseID(format, strings.ToLower(line))
		if err != nil || !id.IsSet() {
			return nil, &InvalidOptionsError{
				Option: "IgnoreRevs",
				Value:  line,
				Reason: "invalid object ID in ignore-revs list",
				Cause:  err,
			}
		}
		if id.IsNull() {
			continue
		}
		parsedIDs = append(parsedIDs, id)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(parsedIDs) == 0 {
		return nil, nil
	}

	localCtx := promisor.WithoutFetch(ctx)
	seen := make(map[object.ID]struct{}, len(parsedIDs))
	out := make([]object.ID, 0, len(parsedIDs))

	for _, id := range parsedIDs {
		resolvedID := id
		if objs != nil {
			obj, err := objs.Object(localCtx, id)
			if err != nil {
				if isContextErr(ctx, err) {
					return nil, ctx.Err()
				}
				if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
					continue
				}
				return nil, err
			}
			obj = object.BindReader(obj, objs)
			commit, err := revision.PeelToCommit(localCtx, obj)
			if err != nil {
				if isContextErr(ctx, err) {
					return nil, ctx.Err()
				}
				if errors.Is(err, object.ErrUnexpectedObjectType) || errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
					continue
				}
				return nil, err
			}
			resolvedID = commit.ID()
		}
		if _, exists := seen[resolvedID]; !exists {
			seen[resolvedID] = struct{}{}
			out = append(out, resolvedID)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func splitRawTextLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func trimRightGitSpace(s string) string {
	end := len(s)
	for end > 0 && lines.IsGitSpace(s[end-1]) {
		end--
	}
	return s[:end]
}

func trimGitSpace(s string) string {
	start := 0
	for start < len(s) && lines.IsGitSpace(s[start]) {
		start++
	}
	end := len(s)
	for end > start && lines.IsGitSpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func parseNonNullHexID(format object.Format, tok string) (object.ID, bool) {
	if len(tok) != format.HexSize() {
		return object.ID{}, false
	}
	id, err := object.ParseID(format, strings.ToLower(tok))
	if err != nil || !id.IsSet() || id.IsNull() {
		return object.ID{}, false
	}
	return id, true
}

func splitByteLines(data []byte) [][]byte {
	starts := computeLineStarts(data)
	numLines := len(starts) - 1
	if numLines <= 0 {
		return nil
	}
	out := make([][]byte, numLines)
	for i := range numLines {
		out[i] = data[starts[i]:starts[i+1]:starts[i+1]]
	}
	return out
}

type lineProfile struct {
	norm     []byte
	trigrams []uint32
}

func buildLineProfile(raw []byte) lineProfile {
	norm := make([]byte, 0, len(raw))
	rem := raw
	for len(rem) > 0 {
		if rem[0] < utf8.RuneSelf {
			b := rem[0]
			rem = rem[1:]
			if lines.IsGitSpace(b) {
				continue
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			norm = append(norm, b)
			continue
		}
		r, w := utf8.DecodeRune(rem)
		rem = rem[w:]
		if r == utf8.RuneError && w == 1 {
			continue
		}
		if unicode.IsSpace(r) {
			continue
		}
		norm = utf8.AppendRune(norm, unicode.ToLower(r))
	}
	var grams []uint32
	if len(norm) >= 3 {
		grams = make([]uint32, len(norm)-2)
		for i := range grams {
			grams[i] = uint32(norm[i])<<16 | uint32(norm[i+1])<<8 | uint32(norm[i+2])
		}
		slices.Sort(grams)
	}
	return lineProfile{norm: norm, trigrams: grams}
}

func profileSimilarity(a, b lineProfile) float64 {
	if len(a.norm) == 0 || len(b.norm) == 0 {
		return 0
	}
	if bytes.Equal(a.norm, b.norm) {
		return 1.0
	}
	if len(a.trigrams) == 0 || len(b.trigrams) == 0 {
		return 0
	}
	// Sorted multiset intersection count.
	overlap := 0
	i, j := 0, 0
	for i < len(a.trigrams) && j < len(b.trigrams) {
		switch {
		case a.trigrams[i] == b.trigrams[j]:
			overlap++
			i++
			j++
		case a.trigrams[i] < b.trigrams[j]:
			i++
		default:
			j++
		}
	}
	if overlap == 0 {
		return 0
	}
	return float64(2*overlap) / float64(len(a.trigrams)+len(b.trigrams))
}

const (
	alignOpNone uint8 = iota
	alignOpSkipParent
	alignOpSkipTarget
	alignOpMatchDiag
	alignOpMatchRepeatParent
)

func alignIgnoredHunkDP(parentProfs, targetProfs []lineProfile, parentStart int, out []int) {
	pCount := len(parentProfs)
	tCount := len(targetProfs)
	if pCount == 0 || tCount == 0 {
		return
	}

	full := int64(pCount)*int64(tCount) <= ignoredFullDPMaxCells
	band := 0
	if !full {
		// Ensure lo[j] <= center(j-1) <= hi[j-1] for all j so (0,0)->(pCount,tCount)
		// is always connected regardless of the (pCount, tCount) aspect ratio.
		step := (pCount + tCount - 1) / tCount
		band = max(ignoredMinDPBand, step)
	}

	colLo := make([]int, tCount+1)
	colHi := make([]int, tCount+1)
	colOff := make([]int, tCount+1)
	totalCells := 0
	for j := 0; j <= tCount; j++ {
		if full {
			colLo[j] = 0
			colHi[j] = pCount
		} else {
			center := int((int64(j) * int64(pCount)) / int64(tCount))
			colLo[j] = max(0, center-band)
			colHi[j] = min(pCount, center+band)
		}
		colOff[j] = totalCells
		totalCells += colHi[j] - colLo[j] + 1
	}

	negInf := math.Inf(-1)
	dp := make([]float64, totalCells)
	ops := make([]uint8, totalCells)
	for k := range dp {
		dp[k] = negInf
	}
	cellAt := func(i, j int) (int, bool) {
		if i < colLo[j] || i > colHi[j] {
			return -1, false
		}
		return colOff[j] + (i - colLo[j]), true
	}

	startIdx, _ := cellAt(0, 0)
	dp[startIdx] = 0

	for j := 0; j <= tCount; j++ {
		for i := colLo[j]; i <= colHi[j]; i++ {
			if i == 0 && j == 0 {
				continue
			}
			bestScore := negInf
			bestOp := alignOpNone

			if i > 0 {
				if upIdx, ok := cellAt(i-1, j); ok && dp[upIdx] > bestScore {
					bestScore = dp[upIdx]
					bestOp = alignOpSkipParent
				}
			}
			if j > 0 {
				if leftIdx, ok := cellAt(i, j-1); ok && dp[leftIdx] > bestScore {
					bestScore = dp[leftIdx]
					bestOp = alignOpSkipTarget
				}
			}
			if i > 0 && j > 0 {
				sim := profileSimilarity(parentProfs[i-1], targetProfs[j-1])
				if sim >= ignoredMinAlignSimilarity {
					relDiff := math.Abs(float64(i-1)/float64(pCount) - float64(j-1)/float64(tCount))
					prox := 1e-4 / (1.0 + relDiff)
					if diagIdx, ok := cellAt(i-1, j-1); ok && !math.IsInf(dp[diagIdx], -1) {
						cand := dp[diagIdx] + sim + prox
						if cand > bestScore {
							bestScore = cand
							bestOp = alignOpMatchDiag
						}
					}
					if leftIdx, ok := cellAt(i, j-1); ok && !math.IsInf(dp[leftIdx], -1) {
						cand := dp[leftIdx] + ignoredSplitRepeatWeight*sim + prox
						if cand > bestScore {
							bestScore = cand
							bestOp = alignOpMatchRepeatParent
						}
					}
				}
			}

			curIdx, _ := cellAt(i, j)
			dp[curIdx] = bestScore
			ops[curIdx] = bestOp
		}
	}

	i, j := pCount, tCount
	for i > 0 || j > 0 {
		curIdx, ok := cellAt(i, j)
		if !ok {
			break
		}
		switch ops[curIdx] {
		case alignOpMatchDiag:
			out[j-1] = parentStart + (i - 1)
			i--
			j--
		case alignOpMatchRepeatParent:
			out[j-1] = parentStart + (i - 1)
			j--
		case alignOpSkipParent:
			i--
		case alignOpSkipTarget:
			j--
		default:
			return
		}
	}
}

func matchIgnoredLinesDefault(req IgnoredLineRequest) []int {
	if req.TargetCount <= 0 || len(req.ParentLines) == 0 || len(req.TargetLines) == 0 {
		return nil
	}
	if req.TargetStart < 0 || req.TargetStart >= len(req.TargetLines) {
		return nil
	}
	tCount := min(req.TargetCount, len(req.TargetLines)-req.TargetStart)
	out := make([]int, tCount)
	for i := range out {
		out[i] = -1
	}

	pStart := max(0, min(req.ParentStart, len(req.ParentLines)))
	pCount := max(0, min(req.ParentCount, len(req.ParentLines)-pStart))

	targetProfs := make([]lineProfile, tCount)
	for j := range tCount {
		targetProfs[j] = buildLineProfile(req.TargetLines[req.TargetStart+j])
	}

	var parentProfs []lineProfile
	if pCount > 0 {
		parentProfs = make([]lineProfile, pCount)
		for i := range pCount {
			parentProfs[i] = buildLineProfile(req.ParentLines[pStart+i])
		}
		alignIgnoredHunkDP(parentProfs, targetProfs, pStart, out)
	}

	// High-confidence nearest-line fallback across the parent file for lines not
	// matched inside the hunk (e.g., pure insertion hunks or moved reformatted lines).
	var fullParentProfs []lineProfile
	parentBuilt := false
	for j := range tCount {
		if out[j] >= 0 || len(targetProfs[j].norm) < ignoredMinFallbackNormBytes {
			continue
		}
		parentAnchor := pStart
		if pCount > 0 {
			parentAnchor = pStart + int((int64(j)*int64(pCount))/int64(tCount))
		}
		parentAnchor = min(parentAnchor, len(req.ParentLines)-1)
		lo := 0
		hi := len(req.ParentLines)
		if len(req.ParentLines) > 2*ignoredFallbackScanRadius {
			lo = max(0, parentAnchor-ignoredFallbackScanRadius)
			hi = min(len(req.ParentLines), parentAnchor+ignoredFallbackScanRadius+1)
		}
		if !parentBuilt {
			fullParentProfs = make([]lineProfile, len(req.ParentLines))
			for i := range pCount {
				fullParentProfs[pStart+i] = parentProfs[i]
			}
			parentBuilt = true
		}

		bestIdx := -1
		bestSim := ignoredMinFallbackSimilarity
		bestDist := 0
		for pIdx := lo; pIdx < hi; pIdx++ {
			if fullParentProfs[pIdx].norm == nil && len(req.ParentLines[pIdx]) > 0 {
				fullParentProfs[pIdx] = buildLineProfile(req.ParentLines[pIdx])
			}
			sim := profileSimilarity(targetProfs[j], fullParentProfs[pIdx])
			if sim < ignoredMinFallbackSimilarity {
				continue
			}
			dist := parentAnchor - pIdx
			if dist < 0 {
				dist = -dist
			}
			if bestIdx < 0 || sim > bestSim || (sim == bestSim && dist < bestDist) {
				bestIdx = pIdx
				bestSim = sim
				bestDist = dist
			}
		}
		if bestIdx >= 0 {
			out[j] = bestIdx
		}
	}

	return out
}

type ignoredLineAssignment struct {
	toParent bool
	sLno     int
}

func buildIgnoredAssignments(mapped []int, parentLineCount, tlno, count int) []ignoredLineAssignment {
	out := make([]ignoredLineAssignment, count)
	for i := range count {
		if i < len(mapped) && mapped[i] >= 0 && mapped[i] < parentLineCount {
			out[i] = ignoredLineAssignment{toParent: true, sLno: mapped[i]}
		} else {
			out[i] = ignoredLineAssignment{toParent: false, sLno: tlno + i}
		}
	}
	return out
}
