package patch

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
)

const (
	// Standard 64-bit FNV-1a parameters for whitespace-insensitive line screening.
	fnv64Offset uint64 = 14695981039346656037
	fnv64Prime  uint64 = 1099511628211
)

// HunkOutcome records the outcome of one hunk in a [PathOutcome].
type HunkOutcome struct {
	HunkOrdinal     int
	OriginalOrdinal int
	Applied         bool
	Rejected        bool
	AppliedLine     int // 1-based line position where hunk applied
	LineOffset      int // signed line offset from declared position
	LeadingContext  int
	TrailingContext int
	ReducedLeading  int
	ReducedTrailing int
	ContextReduced  bool
	FailureReason   string
}

// RejectedHunk holds one failed hunk preserved in reject mode without writing a
// `.rej` file on disk.
type RejectedHunk struct {
	HunkOrdinal     int
	OriginalOrdinal int
	Hunk            Hunk
	WireBytes       []byte
	Reason          string
}

// RejectedPatchText formats the rejected hunks for outcome in Git's `diff
// a/<path> b/<path>\t(rejected hunks)\n` format as pure in-memory bytes without
// writing `.rej` files.
func RejectedPatchText(outcome PathOutcome) []byte {
	if len(outcome.RejectedHunks) == 0 {
		return nil
	}
	var sb strings.Builder
	target := outcome.NewPath
	if target == "" {
		target = outcome.OldPath
	}
	sb.WriteString("diff a/")
	sb.WriteString(target)
	sb.WriteString(" b/")
	sb.WriteString(target)
	sb.WriteString("\t(rejected hunks)\n")
	for _, rh := range outcome.RejectedHunks {
		sb.Write(rh.WireBytes)
		if len(rh.WireBytes) > 0 && rh.WireBytes[len(rh.WireBytes)-1] != '\n' {
			sb.WriteByte('\n')
		}
	}
	return []byte(sb.String())
}

type imageLine struct {
	raw     string
	digest  uint64
	common  bool
	patched bool
}

type textImage struct {
	lines []imageLine
}

func isASCIIWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

// lineFingerprint hashes only the non-whitespace bytes of s with 64-bit FNV-1a
// so exact, space-change-ignoring, and whitespace-fixing matches all share an
// invariant fast-rejection fingerprint.
func lineFingerprint(s string) uint64 {
	h := fnv64Offset
	for i := 0; i < len(s); i++ {
		if !isASCIIWhitespace(s[i]) {
			h ^= uint64(s[i])
			h *= fnv64Prime
		}
	}
	return h
}

func prepareTextImage(data []byte) textImage {
	if len(data) == 0 {
		return textImage{}
	}
	all := string(data)
	n := strings.Count(all, "\n")
	if all[len(all)-1] != '\n' {
		n++
	}
	lines := make([]imageLine, 0, n)
	for len(all) > 0 {
		var seg string
		if nl := strings.IndexByte(all, '\n'); nl >= 0 {
			seg = all[:nl+1]
			all = all[nl+1:]
		} else {
			seg = all
			all = ""
		}
		lines = append(lines, imageLine{
			raw:    seg,
			digest: lineFingerprint(seg),
		})
	}
	return textImage{lines: lines}
}

func (img *textImage) bytes() []byte {
	if len(img.lines) == 0 {
		return []byte{}
	}
	total := 0
	for _, l := range img.lines {
		total += len(l.raw)
	}
	out := make([]byte, 0, total)
	for _, l := range img.lines {
		out = append(out, l.raw...)
	}
	return out
}

func (img *textImage) trimFirst() {
	if len(img.lines) > 0 {
		img.lines = img.lines[1:]
	}
}

func (img *textImage) trimLast() {
	if len(img.lines) > 0 {
		img.lines = img.lines[:len(img.lines)-1]
	}
}

// matchCollapsedWhitespace reports whether a and b are identical after trimming
// trailing CR/LF line endings and collapsing any non-empty run of ASCII
// whitespace to a single separator (requiring whitespace runs to occur at the
// same boundaries so adjacent words never merge).
func matchCollapsedWhitespace(a, b string) bool {
	a = strings.TrimRight(a, "\r\n")
	b = strings.TrimRight(b, "\r\n")

	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		spaceA := isASCIIWhitespace(a[ia])
		spaceB := isASCIIWhitespace(b[ib])
		if spaceA != spaceB {
			return false
		}
		if spaceA {
			for ia < len(a) && isASCIIWhitespace(a[ia]) {
				ia++
			}
			for ib < len(b) && isASCIIWhitespace(b[ib]) {
				ib++
			}
			continue
		}
		if a[ia] != b[ib] {
			return false
		}
		ia++
		ib++
	}
	return ia == len(a) && ib == len(b)
}

// adoptMatchedLines updates preimage and common context entries in postimage to
// carry the matched/fixed target spelling.
func adoptMatchedLines(pre, post *textImage, replacement []string) {
	updatedPre := make([]imageLine, len(replacement))
	for i, text := range replacement {
		updatedPre[i] = imageLine{
			raw:    text,
			digest: lineFingerprint(text),
		}
		if i < len(pre.lines) {
			updatedPre[i].common = pre.lines[i].common
			updatedPre[i].patched = pre.lines[i].patched
		}
	}
	pre.lines = updatedPre

	ctxIdx := 0
	updatedPost := make([]imageLine, 0, len(post.lines))
	for _, pl := range post.lines {
		if !pl.common {
			updatedPost = append(updatedPost, pl)
			continue
		}
		for ctxIdx < len(pre.lines) && !pre.lines[ctxIdx].common {
			ctxIdx++
		}
		repl := pre.lines[ctxIdx]
		repl.common = true
		updatedPost = append(updatedPost, repl)
		ctxIdx++
	}
	post.lines = updatedPost
}

func matchWithCollapsedWhitespace(img, pre, post *textImage, at, preLimit int) bool {
	for i := 0; i < preLimit; i++ {
		if !matchCollapsedWhitespace(img.lines[at+i].raw, pre.lines[i].raw) {
			return false
		}
	}
	for i := preLimit; i < len(pre.lines); i++ {
		if !whitespace.IsBlankLine([]byte(pre.lines[i].raw)) {
			return false
		}
	}

	replacement := make([]string, len(pre.lines))
	for i := 0; i < preLimit; i++ {
		replacement[i] = img.lines[at+i].raw
	}
	for i := preLimit; i < len(pre.lines); i++ {
		replacement[i] = pre.lines[i].raw
	}
	adoptMatchedLines(pre, post, replacement)
	return true
}

func tryMatchAt(
	opts ApplyOptions,
	img *textImage,
	pre, post *textImage,
	at int,
	wsRule whitespace.Rule,
	anchorStart, anchorEnd, inaccurateEOFStripped bool,
) bool {
	if anchorStart && at != 0 {
		return false
	}

	var preLimit int
	if at+len(pre.lines) <= len(img.lines) {
		preLimit = len(pre.lines)
		if anchorEnd && at+len(pre.lines) != len(img.lines) {
			return false
		}
	} else if opts.WhitespaceAction == WhitespaceFix && (wsRule.Flags&whitespace.BlankAtEOF) != 0 {
		preLimit = len(img.lines) - at
	} else {
		return false
	}

	for i := 0; i < preLimit; i++ {
		tgt := img.lines[at+i]
		if tgt.patched || pre.lines[i].digest != tgt.digest {
			return false
		}
	}

	if preLimit == len(pre.lines) {
		exact := true
		for i := 0; i < preLimit; i++ {
			if img.lines[at+i].raw != pre.lines[i].raw {
				exact = false
				break
			}
		}
		if exact {
			return !anchorEnd || at+preLimit == len(img.lines)
		}
		if inaccurateEOFStripped && preLimit > 0 && matchInaccurateEOFExact(img, pre, at, anchorEnd) {
			return true
		}
	} else {
		// Preimage extends beyond EOF while removing trailing blank lines under
		// WhitespaceFix: require at least one non-blank anchor line before EOF.
		hasNonBlank := false
		for i := 0; i < preLimit; i++ {
			if !whitespace.IsBlankLine([]byte(pre.lines[i].raw)) {
				hasNonBlank = true
				break
			}
		}
		if !hasNonBlank {
			return false
		}
	}

	if opts.WhitespaceMatch == WhitespaceMatchSpaceChange || opts.WhitespaceMatch == WhitespaceMatchAll {
		return matchWithCollapsedWhitespace(img, pre, post, at, preLimit)
	}

	if opts.WhitespaceAction != WhitespaceFix {
		return false
	}

	replacement := make([]string, len(pre.lines))
	for i := 0; i < preLimit; i++ {
		fixPre, _ := whitespace.FixLine(pre.lines[i].raw, wsRule)
		fixTgt, _ := whitespace.FixLine(img.lines[at+i].raw, wsRule)
		if fixPre != fixTgt {
			matchedWithLF := false
			if inaccurateEOFStripped && i == preLimit-1 && preLimit == len(pre.lines) && strings.HasSuffix(img.lines[at+i].raw, "\n") {
				fixPreWithLF, _ := whitespace.FixLine(pre.lines[i].raw+"\n", wsRule)
				matchedWithLF = fixPreWithLF == fixTgt
			}
			if !matchedWithLF {
				return false
			}
		}
		replacement[i] = fixTgt
	}
	for i := preLimit; i < len(pre.lines); i++ {
		fixPre, _ := whitespace.FixLine(pre.lines[i].raw, wsRule)
		if !whitespace.IsBlankLine([]byte(fixPre)) {
			return false
		}
		replacement[i] = fixPre
	}
	adoptMatchedLines(pre, post, replacement)
	return true
}

func matchInaccurateEOFExact(img, pre *textImage, at int, anchorEnd bool) bool {
	if len(pre.lines) == 0 {
		if anchorEnd {
			return at == len(img.lines)
		}
		return at <= len(img.lines)
	}
	if at+len(pre.lines) > len(img.lines) {
		return false
	}
	if anchorEnd && at+len(pre.lines) != len(img.lines) {
		return false
	}
	lastIdx := len(pre.lines) - 1
	for i := 0; i < lastIdx; i++ {
		if img.lines[at+i].raw != pre.lines[i].raw {
			return false
		}
	}
	lastImg := img.lines[at+lastIdx].raw
	lastPre := pre.lines[lastIdx].raw
	return lastImg == lastPre || lastImg == lastPre+"\n"
}

// locateHunk searches for preimage in img starting at declared (subject to
// start/end anchors) and then expanding symmetrically at distances 1, 2, ...,
// preferring the forward offset (+dist) ahead of the backward offset (-dist).
func locateHunk(
	opts ApplyOptions,
	img *textImage,
	pre, post *textImage,
	declared int,
	wsRule whitespace.Rule,
	anchorStart, anchorEnd, inaccurateEOFStripped bool,
) int {
	if opts.AllowOverlap && anchorStart && anchorEnd && len(img.lines) != len(pre.lines) {
		anchorStart = false
	}
	origin := declared
	if anchorStart {
		origin = 0
	} else if anchorEnd {
		origin = len(img.lines) - len(pre.lines)
	}
	if origin < 0 || origin > len(img.lines) {
		origin = len(img.lines)
	}

	if tryMatchAt(opts, img, pre, post, origin, wsRule, anchorStart, anchorEnd, inaccurateEOFStripped) {
		return origin
	}
	if anchorStart {
		return -1
	}

	maxDist := max(origin, len(img.lines)-origin)
	for dist := 1; dist <= maxDist; dist++ {
		if fwd := origin + dist; fwd <= len(img.lines) {
			if tryMatchAt(opts, img, pre, post, fwd, wsRule, anchorStart, anchorEnd, inaccurateEOFStripped) {
				return fwd
			}
		}
		if bwd := origin - dist; bwd >= 0 {
			if tryMatchAt(opts, img, pre, post, bwd, wsRule, anchorStart, anchorEnd, inaccurateEOFStripped) {
				return bwd
			}
		}
	}
	return -1
}

func updateTextImage(opts ApplyOptions, img *textImage, appliedPos int, pre, post *textImage, inaccurateEOFStripped bool) {
	preLimit := min(len(pre.lines), len(img.lines)-appliedPos)

	// Restore the trailing '\n' stripped under InaccurateEOF when the matched
	// final target line was newline-terminated and the final postimage line has
	// not already inherited that '\n' via context adoption.
	restoreTrailingLF := inaccurateEOFStripped &&
		preLimit > 0 &&
		appliedPos+preLimit <= len(img.lines) &&
		strings.HasSuffix(img.lines[appliedPos+preLimit-1].raw, "\n")

	inserted := make([]imageLine, len(post.lines))
	copy(inserted, post.lines)
	if restoreTrailingLF && len(inserted) > 0 && !strings.HasSuffix(inserted[len(inserted)-1].raw, "\n") {
		inserted[len(inserted)-1].raw += "\n"
		inserted[len(inserted)-1].digest = lineFingerprint(inserted[len(inserted)-1].raw)
	}
	if !opts.AllowOverlap {
		for i := range inserted {
			inserted[i].patched = true
		}
	}

	oldLen := len(img.lines)
	newLen := oldLen - preLimit + len(inserted)
	if len(inserted) <= preLimit {
		copy(img.lines[appliedPos:], inserted)
		copy(img.lines[appliedPos+len(inserted):], img.lines[appliedPos+preLimit:oldLen])
		clear(img.lines[newLen:oldLen])
		img.lines = img.lines[:newLen]
		return
	}
	img.lines = slices.Grow(img.lines, newLen-oldLen)
	img.lines = img.lines[:newLen]
	copy(img.lines[appliedPos+len(inserted):newLen], img.lines[appliedPos+preLimit:oldLen])
	copy(img.lines[appliedPos:], inserted)
}

func hunkHasCRLFInOld(hunks []Hunk) bool {
	for _, h := range hunks {
		for _, hl := range h.Lines {
			if (hl.Kind == LineContext || hl.Kind == LineRemoved) && strings.HasSuffix(hl.Text, "\r\n") {
				return true
			}
		}
	}
	return false
}

func formatSingleHunkWire(h Hunk) []byte {
	var sb strings.Builder
	if h.PreservedHeader != "" {
		sb.WriteString(h.PreservedHeader)
		if !strings.HasSuffix(h.PreservedHeader, "\n") {
			sb.WriteByte('\n')
		}
	} else {
		sb.WriteString(FormatHunkHeader(h.OldStart, h.OldCount, h.NewStart, h.NewCount, h.Heading))
	}
	for _, hl := range h.Lines {
		var pfx byte
		switch hl.Kind {
		case LineContext:
			pfx = ' '
		case LineRemoved:
			pfx = '-'
		case LineAdded:
			pfx = '+'
		}
		sb.WriteByte(pfx)
		sb.WriteString(hl.Text)
		if !hl.HasNewline {
			sb.WriteString("\n\\ No newline at end of file\n")
		}
	}
	return []byte(sb.String())
}

type fileFragmentsResult struct {
	content            []byte
	hunkOutcomes       []HunkOutcome
	rejectedHunks      []RejectedHunk
	whitespaceFindings []WhitespaceFinding
	fixedWhitespace    int
	failedHunkOrd      int
	failedCondition    ApplyFailureCondition
	failedReason       string
}

func applyTextFragments(
	path string,
	patchOrd int,
	initial []byte,
	hunks []Hunk,
	origOrdinals []int,
	targetMode object.Mode,
	baseRule whitespace.Rule,
	opts ApplyOptions,
	suppressWSFindings bool,
) (fileFragmentsResult, bool) {
	wsRule := baseRule
	if wsRule.TabWidth == 0 {
		wsRule.TabWidth = whitespace.DefaultTabWidth
	}
	if targetMode == object.ModeSymlink {
		wsRule.Flags &^= whitespace.IncompleteLine
	}

	img := prepareTextImage(initial)
	var out fileFragmentsResult
	out.hunkOutcomes = make([]HunkOutcome, 0, len(hunks))

	// First pass: detect CRLF-in-old context and collect whitespace violations
	// across all hunks of this file patch.
	hasPriorWSViolation := false
	for hIdx, h := range hunks {
		hOrd := hIdx + 1
		if hIdx < len(origOrdinals) && origOrdinals[hIdx] > 0 {
			hOrd = origOrdinals[hIdx]
		}
		for lIdx, hl := range h.Lines {
			switch hl.Kind {
			case LineContext:
				if strings.HasSuffix(hl.Text, "\r\n") {
					wsRule.Flags |= whitespace.CRAtEOL
				}
				if !opts.Reverse && opts.WhitespaceAction == WhitespaceFix {
					if flags, _ := whitespace.CheckLine(hl.Text, wsRule); flags != 0 {
						hasPriorWSViolation = true
					}
				}
			case LineRemoved:
				if strings.HasSuffix(hl.Text, "\r\n") {
					wsRule.Flags |= whitespace.CRAtEOL
				}
			case LineAdded:
				if opts.WhitespaceAction != WhitespaceNowarn {
					flags, spans := whitespace.CheckLine(hl.Text, wsRule)
					if flags != 0 {
						hasPriorWSViolation = true
						if !suppressWSFindings {
							out.whitespaceFindings = append(out.whitespaceFindings, WhitespaceFinding{
								Path:         path,
								PatchOrdinal: patchOrd,
								HunkOrdinal:  hOrd,
								LineOrdinal:  lIdx + 1,
								LineText:     strings.TrimSuffix(hl.Text, "\n"),
								Flags:        flags,
								Spans:        slices.Clone(spans),
								Fixed:        opts.WhitespaceAction == WhitespaceFix,
							})
						}
					}
				}
			}
		}
	}

	minCtx := math.MaxInt
	if opts.ReduceContext {
		minCtx = opts.MinContext
	}

	maxPreCap, maxPostCap := 0, 0
	for _, h := range hunks {
		maxPreCap = max(maxPreCap, h.OldCount, len(h.Lines))
		maxPostCap = max(maxPostCap, h.NewCount, len(h.Lines))
	}
	var preScratch, postScratch []imageLine
	if maxPreCap > 0 {
		preScratch = make([]imageLine, 0, maxPreCap)
	}
	if maxPostCap > 0 {
		postScratch = make([]imageLine, 0, maxPostCap)
	}

	for hIdx, h := range hunks {
		hOrd := hIdx + 1
		origOrd := hOrd
		if hIdx < len(origOrdinals) && origOrdinals[hIdx] > 0 {
			origOrd = origOrdinals[hIdx]
		}

		pre := textImage{lines: preScratch[:0]}
		post := textImage{lines: postScratch[:0]}
		leading := 0
		trailing := 0
		seenEdit := false
		newBlankAtEnd := 0
		firstBlankLineOrd := 0
		hunkFixedWS := 0

		for lIdx, hl := range h.Lines {
			switch hl.Kind {
			case LineContext:
				if !seenEdit {
					leading++
				} else {
					trailing++
				}
				dg := lineFingerprint(hl.Text)
				pre.lines = append(pre.lines, imageLine{
					raw:    hl.Text,
					digest: dg,
					common: true,
				})
				post.lines = append(post.lines, imageLine{
					raw:    hl.Text,
					digest: dg,
					common: true,
				})
				if len(hl.Text) > 0 && ((wsRule.Flags&whitespace.BlankAtEOF) != 0 || hl.Text == "\n") && whitespace.IsBlankLine([]byte(hl.Text)) {
					// Preserve newBlankAtEnd across trailing blank context lines.
				} else {
					newBlankAtEnd = 0
				}

			case LineRemoved:
				seenEdit = true
				trailing = 0
				newBlankAtEnd = 0
				pre.lines = append(pre.lines, imageLine{
					raw:    hl.Text,
					digest: lineFingerprint(hl.Text),
				})

			case LineAdded:
				seenEdit = true
				trailing = 0
				if opts.NoAdd {
					newBlankAtEnd = 0
					continue
				}
				lineText := hl.Text
				if hasPriorWSViolation && opts.WhitespaceAction == WhitespaceFix {
					if fixed, changed := whitespace.FixLine(hl.Text, wsRule); changed {
						lineText = fixed
						hunkFixedWS++
					}
				}
				post.lines = append(post.lines, imageLine{
					raw:    lineText,
					digest: lineFingerprint(lineText),
				})
				if (wsRule.Flags&whitespace.BlankAtEOF) != 0 && whitespace.IsBlankLine([]byte(hl.Text)) {
					if newBlankAtEnd == 0 {
						firstBlankLineOrd = lIdx + 1
					}
					newBlankAtEnd++
				} else {
					newBlankAtEnd = 0
				}
			}
		}

		inaccurateEOFStripped := false
		if opts.InaccurateEOF &&
			len(pre.lines) > 0 && strings.HasSuffix(pre.lines[len(pre.lines)-1].raw, "\n") &&
			len(post.lines) > 0 && strings.HasSuffix(post.lines[len(post.lines)-1].raw, "\n") {
			lp := &pre.lines[len(pre.lines)-1]
			lp.raw = lp.raw[:len(lp.raw)-1]
			lp.digest = lineFingerprint(lp.raw)
			ln := &post.lines[len(post.lines)-1]
			ln.raw = ln.raw[:len(ln.raw)-1]
			ln.digest = lineFingerprint(ln.raw)
			inaccurateEOFStripped = true
		}

		origLeading := leading
		origTrailing := trailing
		curLeading := leading
		curTrailing := trailing

		anchorStart := h.OldStart == 0 || (h.OldStart == 1 && !opts.AllowZeroContext)
		anchorEnd := !opts.AllowZeroContext && seenEdit && curTrailing == 0

		pos := 0
		if h.NewStart > 0 {
			pos = h.NewStart - 1
		}

		var appliedPos int
		for {
			appliedPos = locateHunk(opts, &img, &pre, &post, pos, wsRule, anchorStart, anchorEnd, inaccurateEOFStripped)
			if appliedPos >= 0 {
				break
			}
			if curLeading <= minCtx && curTrailing <= minCtx {
				break
			}
			if anchorStart || anchorEnd {
				anchorStart = false
				anchorEnd = false
				continue
			}
			switch {
			case curLeading > curTrailing:
				pre.trimFirst()
				post.trimFirst()
				pos++
				curLeading--
				if inaccurateEOFStripped && len(pre.lines) == 0 {
					if len(post.lines) > 0 {
						ln := &post.lines[len(post.lines)-1]
						ln.raw += "\n"
						ln.digest = lineFingerprint(ln.raw)
					}
					inaccurateEOFStripped = false
				}
			case curTrailing > curLeading:
				pre.trimLast()
				post.trimLast()
				curTrailing--
				inaccurateEOFStripped = false
			default:
				// Equal context on both sides: trim symmetrically in one step.
				pre.trimFirst()
				post.trimFirst()
				pos++
				curLeading--
				pre.trimLast()
				post.trimLast()
				curTrailing--
				inaccurateEOFStripped = false
			}
		}

		if appliedPos < 0 {
			reason := fmt.Sprintf("patch hunk #%d did not match target %q at line %d", origOrd, path, h.OldStart)
			out.hunkOutcomes = append(out.hunkOutcomes, HunkOutcome{
				HunkOrdinal:     hOrd,
				OriginalOrdinal: origOrd,
				Applied:         false,
				Rejected:        opts.Reject,
				LeadingContext:  origLeading,
				TrailingContext: origTrailing,
				ReducedLeading:  curLeading,
				ReducedTrailing: curTrailing,
				FailureReason:   reason,
			})
			if !opts.Reject {
				out.failedHunkOrd = origOrd
				out.failedCondition = ConditionHunkMismatch
				out.failedReason = reason
				return out, false
			}
			out.rejectedHunks = append(out.rejectedHunks, RejectedHunk{
				HunkOrdinal:     hOrd,
				OriginalOrdinal: origOrd,
				Hunk:            cloneFilePatch(FilePatch{Hunks: []Hunk{h}}).Hunks[0],
				WireBytes:       formatSingleHunkWire(h),
				Reason:          reason,
			})
			continue
		}

		if newBlankAtEnd > 0 &&
			appliedPos+len(pre.lines) >= len(img.lines) &&
			(wsRule.Flags&whitespace.BlankAtEOF) != 0 &&
			opts.WhitespaceAction != WhitespaceNowarn {
			if !suppressWSFindings {
				out.whitespaceFindings = append(out.whitespaceFindings, WhitespaceFinding{
					Path:         path,
					PatchOrdinal: patchOrd,
					HunkOrdinal:  origOrd,
					LineOrdinal:  firstBlankLineOrd,
					LineText:     "+",
					Flags:        whitespace.BlankAtEOF,
					Fixed:        opts.WhitespaceAction == WhitespaceFix,
				})
			}
			if opts.WhitespaceAction == WhitespaceFix {
				for newBlankAtEnd > 0 && len(post.lines) > 0 {
					post.trimLast()
					inaccurateEOFStripped = false
					newBlankAtEnd--
					hunkFixedWS++
				}
			}
		}

		out.fixedWhitespace += hunkFixedWS
		offset := appliedPos - pos
		if opts.Reverse {
			offset = -offset
		}
		out.hunkOutcomes = append(out.hunkOutcomes, HunkOutcome{
			HunkOrdinal:     hOrd,
			OriginalOrdinal: origOrd,
			Applied:         true,
			AppliedLine:     appliedPos + 1,
			LineOffset:      offset,
			LeadingContext:  origLeading,
			TrailingContext: origTrailing,
			ReducedLeading:  curLeading,
			ReducedTrailing: curTrailing,
			ContextReduced:  curLeading != origLeading || curTrailing != origTrailing,
		})
		updateTextImage(opts, &img, appliedPos, &pre, &post, inaccurateEOFStripped)
	}

	out.content = img.bytes()
	return out, true
}

func resolveFullBinaryID(side diff.Side, abbrevStr string, format object.Format) (object.ID, bool) {
	if side.ID.IsSet() {
		if !format.Valid() || side.ID.Format() == format {
			return side.ID, true
		}
		return object.ID{}, false
	}
	if !side.Present {
		return nullObjectID(format), true
	}
	if abbrevStr != "" && format.Valid() && len(abbrevStr) == format.HexSize() {
		if id, err := object.ParseID(format, abbrevStr); err == nil {
			return id, true
		}
	}
	return object.ID{}, false
}

func applyBinaryPatchContent(
	path string,
	initial []byte,
	fp FilePatch,
	format object.Format,
) ([]byte, ApplyFailureCondition, string, bool) {
	if !format.Valid() {
		format = object.SHA1
	}
	if fp.BinaryNotice && !fp.HasBinaryPayload {
		return nil, ConditionBinaryMissingPayload, fmt.Sprintf("binary diff notice for %q omits binary payload", path), false
	}

	oldID, okOld := resolveFullBinaryID(fp.Diff.Old, fp.OldAbbrev, format)
	newID, okNew := resolveFullBinaryID(fp.Diff.New, fp.NewAbbrev, format)
	if fp.PreservedWire != nil {
		fullOld := fp.PreservedWire.OldFullIDKnown || len(fp.OldAbbrev) == format.HexSize()
		fullNew := fp.PreservedWire.NewFullIDKnown || len(fp.NewAbbrev) == format.HexSize()
		if !fullOld || !fullNew {
			okOld = false
		}
	}
	if !okOld || !okNew {
		return nil, ConditionBinaryMissingFullIndex, fmt.Sprintf("cannot apply binary patch to %q without full old and new blob IDs", path), false
	}

	if fp.Diff.Old.Present {
		actualOld := computeRawObjectID(format, object.KindBlob, initial)
		if actualOld != oldID {
			return nil, ConditionBinaryPreimageMismatch, fmt.Sprintf("binary preimage of %q (%s) does not match expected %s", path, actualOld, oldID), false
		}
	} else if len(initial) != 0 {
		return nil, ConditionBinaryPreimageMismatch, fmt.Sprintf("binary creation patch for %q requires empty preimage", path), false
	}

	if !fp.Diff.New.Present || newID.IsNull() {
		if !fp.HasBinaryPayload || fp.Binary.Forward.Kind == "" {
			return nil, ConditionBinaryMissingPayload, fmt.Sprintf("missing binary patch payload for %q", path), false
		}
		out, err := ApplyBinaryBody(initial, fp.Binary.Forward)
		if err != nil {
			return nil, ConditionBinaryDeltaFailed, fmt.Sprintf("binary deletion payload failed for %q: %v", path, err), false
		}
		if len(out) != 0 {
			return nil, ConditionBinaryResultMismatch, fmt.Sprintf("binary deletion payload for %q left %d bytes", path, len(out)), false
		}
		return []byte{}, "", "", true
	}

	if !fp.HasBinaryPayload || fp.Binary.Forward.Kind == "" {
		return nil, ConditionBinaryMissingPayload, fmt.Sprintf("missing binary patch payload for %q", path), false
	}

	resBytes, err := ApplyBinaryBody(initial, fp.Binary.Forward)
	if err != nil {
		return nil, ConditionBinaryDeltaFailed, fmt.Sprintf("binary delta failed for %q: %v", path, err), false
	}

	actualNew := computeRawObjectID(format, object.KindBlob, resBytes)
	if actualNew != newID {
		return nil, ConditionBinaryResultMismatch, fmt.Sprintf("binary patch to %q produced %s, expected %s", path, actualNew, newID), false
	}
	return resBytes, "", "", true
}
