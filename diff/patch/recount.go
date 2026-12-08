package patch

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
)

// RecountWire rewrites ordinary unified hunk headers (`@@ -oldStart[,oldCount]
// +newStart[,newCount] @@...`) in patchWire by deriving `oldCount` and
// `newCount` from the immediately following hunk body records (`' '`, `'\n'`,
// `'-'`, `'+'`, and `'\ '` no-newline markers), leaving binary payloads and
// malformed hunk bodies untouched so strict [Parse] validates the resulting
// stream.
func RecountWire(patchWire []byte) []byte {
	if len(patchWire) == 0 {
		return nil
	}
	pLines := splitPatchLines(patchWire)
	var out strings.Builder
	out.Grow(len(patchWire) + 32)

	inGitBinary := false
	for i := 0; i < len(pLines); i++ {
		l := pLines[i]
		s := l.stripped
		if strings.HasPrefix(s, "diff ") || isTraditionalUnifiedStart(pLines, i) {
			inGitBinary = false
		} else if s == "GIT binary patch" {
			inGitBinary = true
		}

		if !inGitBinary && l.hasNL && strings.HasPrefix(s, "@@ -") {
			oldStart, _, newStart, _, heading, err := parseOrdinaryHunkHeader(s, l.offset)
			if err == nil {
				oldCnt, newCnt, nextIdx, ok := recountBodyLines(pLines, i+1)
				if ok {
					writeRecountedHunkHeader(&out, oldStart, oldCnt, newStart, newCnt, heading)
					for j := i + 1; j < nextIdx; j++ {
						out.WriteString(pLines[j].raw)
					}
					i = nextIdx - 1
					continue
				}
			}
		}
		out.WriteString(l.raw)
	}
	return []byte(out.String())
}

func recountBodyLines(pLines []rawLine, idx int) (oldCnt, newCnt, nextIdx int, ok bool) {
	if idx >= len(pLines) {
		return 0, 0, idx, false
	}
	for idx < len(pLines) {
		l := pLines[idx]
		s := l.stripped
		if s == "" {
			if !l.hasNL {
				return 0, 0, idx, false
			}
			oldCnt++
			newCnt++
			idx++
			continue
		}
		switch s[0] {
		case ' ':
			oldCnt++
			newCnt++
			idx++
		case '-':
			oldCnt++
			idx++
		case '+':
			newCnt++
			idx++
		case '\\':
			idx++
		case '@':
			if strings.HasPrefix(s, "@@ ") {
				return oldCnt, newCnt, idx, true
			}
			return 0, 0, idx, false
		case 'd':
			if strings.HasPrefix(s, "diff ") {
				return oldCnt, newCnt, idx, true
			}
			return 0, 0, idx, false
		default:
			if isTraditionalUnifiedStart(pLines, idx) {
				return oldCnt, newCnt, idx, true
			}
			return 0, 0, idx, false
		}
	}
	return oldCnt, newCnt, idx, true
}

func writeRecountedHunkHeader(out *strings.Builder, oldStart, oldCnt, newStart, newCnt int, heading string) {
	out.WriteString("@@ -")
	out.WriteString(strconv.Itoa(oldStart))
	out.WriteByte(',')
	out.WriteString(strconv.Itoa(oldCnt))
	out.WriteString(" +")
	out.WriteString(strconv.Itoa(newStart))
	out.WriteByte(',')
	out.WriteString(strconv.Itoa(newCnt))
	out.WriteString(" @@")
	if heading != "" {
		out.WriteByte(' ')
		out.WriteString(heading)
	}
	out.WriteByte('\n')
}

func squashSlashes(s string) string {
	if !strings.Contains(s, "//") {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	prevSlash := false
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			if prevSlash {
				continue
			}
			prevSlash = true
		} else {
			prevSlash = false
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

func stripNComponents(s string, n int) (string, bool) {
	if n == 0 {
		return squashSlashes(s), s != ""
	}
	cur := s
	for k := 0; k < n; k++ {
		sl := strings.IndexByte(cur, '/')
		if sl < 0 {
			return "", false
		}
		cur = cur[sl+1:]
	}
	cur = squashSlashes(cur)
	if cur == "" {
		return "", false
	}
	return cur, true
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func allASCIIDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			return false
		}
	}
	return true
}

// parseUnifiedTimestamp parses a unified-diff timestamp of the form
// `YYYY-MM-DD HH:MM:SS[.frac][ [+-]HH[:]MM]` (or 2-digit year `YY-MM-DD` when
// allowShortYear is true), returning the parsed timestamp and whether any
// fractional-second digits were non-zero.
func parseUnifiedTimestamp(ts string, allowShortYear, requireTZ bool) (parsed time.Time, hasNonZeroFrac bool, ok bool) {
	date, rest, hasSpace := strings.Cut(ts, " ")
	if !hasSpace {
		return time.Time{}, false, false
	}
	var dateLayout string
	switch len(date) {
	case 10:
		dateLayout = "2006-01-02"
	case 8:
		if !allowShortYear {
			return time.Time{}, false, false
		}
		dateLayout = "06-01-02"
	default:
		return time.Time{}, false, false
	}

	timePart, tzPart, hasTZ := strings.Cut(rest, " ")
	if requireTZ && !hasTZ {
		return time.Time{}, false, false
	}
	hhmmss, frac, hasDot := strings.Cut(timePart, ".")
	if len(hhmmss) != 8 {
		return time.Time{}, false, false
	}
	if hasDot {
		if !allASCIIDigits(frac) {
			return time.Time{}, false, false
		}
		for i := 0; i < len(frac); i++ {
			if frac[i] != '0' {
				hasNonZeroFrac = true
				break
			}
		}
	}

	layout := dateLayout + " 15:04:05"
	normalized := date + " " + hhmmss
	if hasTZ {
		var tzLayout string
		switch {
		case len(tzPart) == 5 && (tzPart[0] == '+' || tzPart[0] == '-'):
			tzLayout = " -0700"
		case len(tzPart) == 6 && (tzPart[0] == '+' || tzPart[0] == '-') && tzPart[3] == ':':
			tzLayout = " -07:00"
		default:
			return time.Time{}, false, false
		}
		layout += tzLayout
		normalized += " " + tzPart
	}

	t, err := time.Parse(layout, normalized)
	if err != nil {
		return time.Time{}, false, false
	}
	return t, hasNonZeroFrac, true
}

// trimUnifiedTimestampSuffix strips a trailing unified-diff timestamp
// (`YYYY-MM-DD HH:MM:SS[.frac][ [+-]HH[:]MM]` or 2-digit year) separated by a
// tab or one or more spaces from a non-empty filename prefix.
func trimUnifiedTimestampSuffix(line string) (string, bool) {
	if len(line) == 0 || !isASCIIDigit(line[len(line)-1]) {
		return "", false
	}
	lastSpace := strings.LastIndexByte(line, ' ')
	if lastSpace <= 0 {
		return "", false
	}

	tryAt := func(dateTimeSep int, withTZ bool) (string, bool) {
		for _, dateLen := range []int{10, 8} {
			dateStart := dateTimeSep - dateLen
			if dateStart <= 0 {
				continue
			}
			sep := line[dateStart-1]
			if sep != '\t' && sep != ' ' {
				continue
			}
			if _, _, ok := parseUnifiedTimestamp(line[dateStart:], true, withTZ); !ok {
				continue
			}
			end := dateStart - 1
			if sep == ' ' {
				for end > 0 && line[end-1] == ' ' {
					end--
				}
			}
			if end > 0 {
				return line[:end], true
			}
		}
		return "", false
	}

	tail := line[lastSpace+1:]
	if (len(tail) == 5 || len(tail) == 6) && (tail[0] == '+' || tail[0] == '-') {
		if dateTimeSep := strings.LastIndexByte(line[:lastSpace], ' '); dateTimeSep > 0 {
			if stripped, ok := tryAt(dateTimeSep, true); ok {
				return stripped, true
			}
		}
	}
	return tryAt(lastSpace, false)
}

// isUnixEpochLabel reports whether a traditional unified `---`/`+++` label ends
// with a tab-delimited Unix epoch timestamp (`1970-01-01 00:00:00 +0000` or
// equivalent timezone offset).
func isUnixEpochLabel(label string) bool {
	trimmed := strings.TrimSuffix(label, "\r")
	lastTab := strings.LastIndexByte(trimmed, '\t')
	if lastTab < 0 {
		return false
	}
	t, hasNonZeroFrac, ok := parseUnifiedTimestamp(trimmed[lastTab+1:], false, true)
	return ok && !hasNonZeroFrac && t.Unix() == 0
}

func isIrreversibleRewriteHunkHeader(s string) bool {
	if !strings.HasPrefix(s, "@@ -") {
		return false
	}
	closeIdx := strings.Index(s[4:], " @@")
	if closeIdx < 0 {
		return false
	}
	body := s[4 : 4+closeIdx]
	return strings.HasPrefix(body, "?") || strings.Contains(body, " +?")
}

func checkUnsupportedWireShapes(data []byte) error {
	pLines := splitPatchLines(data)
	inGitBinary := false
	for i := 0; i < len(pLines); i++ {
		s := pLines[i].stripped
		if strings.HasPrefix(s, "diff ") {
			inGitBinary = false
		} else if s == "GIT binary patch" {
			inGitBinary = true
			continue
		}
		if inGitBinary {
			continue
		}
		if strings.HasPrefix(s, "diff --cc ") || strings.HasPrefix(s, "diff --combined ") {
			return &NotApplicableError{
				Condition: ConditionUnsupportedPatchShape,
				Reason:    "combined patches cannot be applied directly",
			}
		}
		if isIrreversibleRewriteHunkHeader(s) {
			return &NotApplicableError{
				Condition: ConditionUnsupportedPatchShape,
				Reason:    "irreversible rewrite patch omits preimage lines",
			}
		}
	}
	return nil
}

// parseWireForApply parses raw patch wire bytes using git-apply path stripping,
// traditional timestamp/epoch detection, optional hunk recounting, and
// unsupported shape refusal.
func parseWireForApply(ctx context.Context, patchWire []byte, opts ApplyOptions) (Patch, error) {
	if err := checkUnsupportedWireShapes(patchWire); err != nil {
		return Patch{}, err
	}
	parseInput := patchWire
	if opts.Recount {
		parseInput = RecountWire(patchWire)
	}

	parsed, err := Parse(ctx, parseInput, ParseOptions{
		Format:             opts.Format,
		StripComponents:    opts.StripComponents,
		SuppressBlankEmpty: true,
	})
	if err != nil {
		return Patch{}, err
	}
	parsed.PreservedWireBytes = bytes.Clone(patchWire)

	for i := range parsed.Files {
		fp := &parsed.Files[i]
		if err := normalizeParsedFilePatchForApply(fp, opts); err != nil {
			return Patch{}, err
		}
	}
	return parsed, nil
}

func normalizeParsedFilePatchForApply(fp *FilePatch, opts ApplyOptions) error {
	// Reject empty zero-edit hunk when Recount is false, and reject empty text
	// diff sections without metadata changes.
	if !opts.Recount {
		for hIdx, h := range fp.Hunks {
			hasEdit := false
			for _, hl := range h.Lines {
				if hl.Kind == LineAdded || hl.Kind == LineRemoved {
					hasEdit = true
					break
				}
			}
			if !hasEdit {
				return &MalformedPatchError{
					Section: fmt.Sprintf("hunk[%d]", hIdx),
					Reason:  "hunk contains neither additions nor removals without recount enabled",
				}
			}
		}
	}

	pw := fp.PreservedWire
	if pw != nil {
		if pw.TraditionalUnified {
			oldEpoch := isUnixEpochLabel(pw.rawMinusLabel)
			newEpoch := isUnixEpochLabel(pw.rawPlusLabel)
			if fp.Diff.Old.Present && fp.Diff.New.Present {
				if oldEpoch && newEpoch {
					return &MalformedPatchError{
						Section: "labels",
						Reason:  "traditional unified patch cannot mark both sides at epoch",
					}
				}
				if oldEpoch {
					fp.Diff.Status = diff.StatusAdded
					fp.Diff.Old.Present = false
					fp.Diff.Old.Path = fp.Diff.New.Path
				} else if newEpoch {
					fp.Diff.Status = diff.StatusDeleted
					fp.Diff.New.Present = false
					fp.Diff.New.Path = fp.Diff.Old.Path
				} else if pw.AmbiguousOldLabel && !pw.AmbiguousNewLabel {
					fp.Diff.Old.Path = fp.Diff.New.Path
					pw.AmbiguousOldLabel = false
				} else if !pw.AmbiguousOldLabel && pw.AmbiguousNewLabel {
					fp.Diff.New.Path = fp.Diff.Old.Path
					pw.AmbiguousNewLabel = false
				} else if len(fp.Diff.Old.Path) < len(fp.Diff.New.Path) && strings.HasPrefix(fp.Diff.New.Path, fp.Diff.Old.Path) {
					// Prefer shorter name when one side carries a backup suffix such as ".orig" or "~".
					fp.Diff.New.Path = fp.Diff.Old.Path
				} else {
					fp.Diff.Old.Path = fp.Diff.New.Path
				}
			}
			if (fp.Diff.Old.Present && pw.AmbiguousOldLabel) || (fp.Diff.New.Present && pw.AmbiguousNewLabel) {
				return &MalformedPatchError{
					Section: "labels",
					Reason:  fmt.Sprintf("unable to strip %d path component(s) from traditional patch header", opts.StripComponents),
				}
			}
		} else {
			if fp.Diff.Status == diff.StatusRenamed || fp.Diff.Status == diff.StatusCopied {
				stripRen := max(opts.StripComponents-1, 0)
				if stripRen > 0 {
					op, ok1 := stripNComponents(fp.Diff.Old.Path, stripRen)
					np, ok2 := stripNComponents(fp.Diff.New.Path, stripRen)
					if !ok1 || !ok2 {
						return &MalformedPatchError{
							Section: "header",
							Reason:  fmt.Sprintf("unable to strip %d component(s) from rename/copy header", stripRen),
						}
					}
					fp.Diff.Old.Path = op
					fp.Diff.New.Path = np
				}
				if pw.hasMinusPlus {
					cfg := resolvedParseConfig{stripComponents: opts.StripComponents}
					mPath, mAmbig, err1 := decodeLabelPath(pw.rawMinusLabel, false, cfg, 0)
					pPath, pAmbig, err2 := decodeLabelPath(pw.rawPlusLabel, true, cfg, 0)
					if err1 != nil || err2 != nil || mAmbig || pAmbig ||
						squashSlashes(mPath) != squashSlashes(fp.Diff.Old.Path) ||
						squashSlashes(pPath) != squashSlashes(fp.Diff.New.Path) {
						return &MalformedPatchError{
							Section: "labels",
							Reason:  "inconsistent filename between rename/copy header and ---/+++ labels",
						}
					}
				}
			} else {
				if (fp.Diff.Old.Present && pw.AmbiguousOldLabel) || (fp.Diff.New.Present && pw.AmbiguousNewLabel) {
					return &MalformedPatchError{
						Section: "header",
						Reason:  fmt.Sprintf("unable to strip %d path component(s) from git patch header", opts.StripComponents),
					}
				}
				if pw.hasHeaderPath && pw.hasMinusPlus {
					if !fp.Diff.Old.Present && fp.Diff.New.Present && squashSlashes(fp.Diff.New.Path) != squashSlashes(pw.headerPath) {
						return &MalformedPatchError{
							Section: "labels",
							Reason:  "inconsistent new filename between git header and +++ label",
						}
					}
					if fp.Diff.Old.Present && !fp.Diff.New.Present && squashSlashes(fp.Diff.Old.Path) != squashSlashes(pw.headerPath) {
						return &MalformedPatchError{
							Section: "labels",
							Reason:  "inconsistent old filename between git header and --- label",
						}
					}
				}
			}

			// An ordinary `index <old>..<new> <mode>` line sets expected old mode
			// only; without an explicit `new mode` or `new file mode` header, the
			// applied file preserves the observed target file mode.
			if !pw.hasExplicitNewMode && fp.Diff.Old.Present && fp.Diff.New.Present {
				fp.Diff.New.Mode = 0
			}

			// Check for empty text section with zero metadata changes.
			if !fp.IsBinary && len(fp.Hunks) == 0 && !hasPatchMetadataChange(*fp) {
				return &MalformedPatchError{
					Section: "patch",
					Reason:  "text patch section has neither hunks nor metadata changes",
				}
			}
		}
	}

	if fp.Diff.Old.Present {
		fp.Diff.Old.Path = squashSlashes(fp.Diff.Old.Path)
		if fp.Diff.Old.Path == "" {
			return &MalformedPatchError{
				Section: "header",
				Reason:  "empty old path after component stripping",
			}
		}
	}
	if fp.Diff.New.Present {
		fp.Diff.New.Path = squashSlashes(fp.Diff.New.Path)
		if fp.Diff.New.Path == "" {
			return &MalformedPatchError{
				Section: "header",
				Reason:  "empty new path after component stripping",
			}
		}
	}

	// Verify creation/deletion hunk constraints.
	if !fp.Diff.Old.Present {
		for _, h := range fp.Hunks {
			if h.OldCount > 0 {
				return &MalformedPatchError{
					Section: "hunk",
					Reason:  "new file patch depends on old contents",
				}
			}
		}
	}
	if !fp.Diff.New.Present {
		for _, h := range fp.Hunks {
			if h.NewCount > 0 {
				return &MalformedPatchError{
					Section: "hunk",
					Reason:  "deleted file patch still produces new contents",
				}
			}
		}
	}

	return nil
}

func hasPatchMetadataChange(fp FilePatch) bool {
	switch fp.Diff.Status {
	case diff.StatusAdded, diff.StatusDeleted, diff.StatusRenamed, diff.StatusCopied:
		return true
	}
	if fp.Diff.Old.Mode != 0 && fp.Diff.New.Mode != 0 && fp.Diff.Old.Mode != fp.Diff.New.Mode {
		return true
	}
	return false
}
