package text

import (
	"context"
	"unicode"

	"github.com/greatliontech/git-go/diff/lines"
)

// trimZDiff3Conflicts trims common identity-equal prefix and suffix lines from
// each conflict's ours and theirs postimages while retaining the untrimmed
// base extent.
func trimZDiff3Conflicts(
	blocks []mergedBlock,
	oursLines, theirsLines []lines.Line,
	rule lines.IdentityRule,
) {
	if rule == nil {
		rule = lines.ExactIdentity()
	}
	for i := range blocks {
		blk := &blocks[i]
		if blk.kind != blockConflict {
			continue
		}
		for blk.Ours.Count > 0 && blk.Theirs.Count > 0 &&
			rule.Equal(oursLines[blk.Ours.Start].Raw, theirsLines[blk.Theirs.Start].Raw) {
			blk.Ours.Start++
			blk.Ours.Count--
			blk.Theirs.Start++
			blk.Theirs.Count--
		}
		for blk.Ours.Count > 0 && blk.Theirs.Count > 0 &&
			rule.Equal(oursLines[blk.Ours.End()-1].Raw, theirsLines[blk.Theirs.End()-1].Raw) {
			blk.Ours.Count--
			blk.Theirs.Count--
		}
	}
}

// refineMergeConflicts refines non-empty conflicting postimages by diffing and
// compacting them with alg and rule, removing equal portions while retaining
// the containing base extent as provenance.
func refineMergeConflicts(
	ctx context.Context,
	blocks []mergedBlock,
	oursLines, theirsLines []lines.Line,
	alg lines.Algorithm,
	rule lines.IdentityRule,
	indentHeuristic bool,
) ([]mergedBlock, error) {
	if len(blocks) == 0 {
		return blocks, nil
	}
	out := make([]mergedBlock, 0, len(blocks))
	for _, blk := range blocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if blk.kind != blockConflict || blk.Ours.Count == 0 || blk.Theirs.Count == 0 {
			out = append(out, blk)
			continue
		}

		subOurs := oursLines[blk.Ours.Start:blk.Ours.End()]
		subTheirs := theirsLines[blk.Theirs.Start:blk.Theirs.End()]
		pairs, err := runCompactedLineDiff(ctx, subOurs, subTheirs, alg, rule, indentHeuristic)
		if err != nil {
			return nil, err
		}
		edits := extractUnmatchedPairs(pairs)
		if len(edits) == 0 {
			// Postimages are line-for-line equal under the active identity rule;
			// settle with ours' spelling while retaining provenance.
			blk.kind = blockEqual
			out = append(out, blk)
			continue
		}
		for _, ed := range edits {
			out = append(out, mergedBlock{
				kind:   blockConflict,
				Base:   blk.Base,
				Ours:   lines.Range{Start: blk.Ours.Start + ed.Old.Start, Count: ed.Old.Count},
				Theirs: lines.Range{Start: blk.Theirs.Start + ed.New.Start, Count: ed.New.Count},
			})
		}
	}
	return out, nil
}

func isWhitespaceOnlyLine(raw string) bool {
	for _, r := range raw {
		if !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func lineHasLetterOrDigit(raw string) bool {
	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func isTrivialGap(gap []lines.Line, profile Profile) bool {
	for i := range gap {
		raw := gap[i].Raw
		if profile == ProfileStandalone {
			if lineHasLetterOrDigit(raw) {
				return false
			}
		} else {
			if !isWhitespaceOnlyLine(raw) {
				return false
			}
		}
	}
	return true
}

// coalesceTrivialGaps merges adjacent conflict blocks separated only by
// whitespace-only lines in [ProfileTree], or separated only by lines
// containing no Unicode letter or digit in [ProfileStandalone].
func coalesceTrivialGaps(
	blocks []mergedBlock,
	oursLines []lines.Line,
	profile Profile,
) []mergedBlock {
	if len(blocks) < 2 {
		return blocks
	}
	writeIdx := 0
	for readIdx := 1; readIdx < len(blocks); readIdx++ {
		cur := &blocks[writeIdx]
		next := blocks[readIdx]
		if cur.kind != blockConflict || next.kind != blockConflict ||
			!isTrivialGap(oursLines[cur.Ours.End():next.Ours.Start], profile) {
			writeIdx++
			blocks[writeIdx] = next
			continue
		}

		baseStart := min(cur.Base.Start, next.Base.Start)
		baseEnd := max(cur.Base.End(), next.Base.End())
		cur.Base = lines.Range{Start: baseStart, Count: baseEnd - baseStart}
		cur.Ours.Count = next.Ours.End() - cur.Ours.Start
		cur.Theirs.Count = next.Theirs.End() - cur.Theirs.Start
	}
	return blocks[:writeIdx+1]
}
