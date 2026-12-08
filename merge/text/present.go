package text

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/greatliontech/git-go/diff/lines"
)

type lineEnding uint8

const (
	eolUnknown lineEnding = iota
	eolLF
	eolCRLF
)

// detectLineEnding classifies line idx in file as CRLF, LF-only, or unknown.
// An incomplete line lacking a terminal LF inspects its immediate predecessor
// when available.
func detectLineEnding(file []lines.Line, idx int) lineEnding {
	n := len(file)
	if n == 0 {
		return eolUnknown
	}
	idx = max(0, min(idx, n-1))
	raw := file[idx].Raw
	if !strings.HasSuffix(raw, "\n") {
		if idx == 0 {
			return eolUnknown
		}
		raw = file[idx-1].Raw
	}
	switch {
	case strings.HasSuffix(raw, "\r\n"):
		return eolCRLF
	case strings.HasSuffix(raw, "\n"):
		return eolLF
	default:
		return eolUnknown
	}
}

// MarkerEOL selects the conflict-marker line ending ("\n" or "\r\n") for a
// region starting at oursStart and theirsStart by inspecting ours' preceding
// (or first) line, theirs' preceding (or first) line, and base's first line.
// It returns "\r\n" when every determinate observation ends with CRLF and at
// least one observation is determinate, and "\n" otherwise.
func MarkerEOL(baseLines, oursLines, theirsLines []lines.Line, oursStart, theirsStart int) string {
	observations := [3]lineEnding{
		detectLineEnding(oursLines, max(0, oursStart)-1),
		detectLineEnding(theirsLines, max(0, theirsStart)-1),
		detectLineEnding(baseLines, 0),
	}
	sawCRLF := false
	for _, obs := range observations {
		switch obs {
		case eolLF:
			return "\n"
		case eolCRLF:
			sawCRLF = true
		}
	}
	if sawCRLF {
		return "\r\n"
	}
	return "\n"
}

// PresentRequest carries an unresolved conflicting [Region], its three original
// tokenized versions, and conflict-marker formatting parameters passed to a
// [Presenter].
type PresentRequest struct {
	Path        string
	Inner       bool
	Depth       int
	RegionIndex int
	Region      Region
	BaseLines   []lines.Line
	OursLines   []lines.Line
	TheirsLines []lines.Line
	Style       ConflictStyle
	MarkerSize  int
	BaseLabel   string
	OursLabel   string
	TheirsLabel string
}

// Presenter renders an unresolved conflicting [Region] into diff lines
// occupying that region in the merged output.
type Presenter interface {
	PresentConflict(ctx context.Context, req PresentRequest) ([]lines.Line, error)
}

// PresenterFunc adapts an ordinary function to [Presenter].
type PresenterFunc func(ctx context.Context, req PresentRequest) ([]lines.Line, error)

// PresentConflict invokes f(ctx, req), or fails with [ErrInvalidMergeOptions]
// when f is nil.
func (f PresenterFunc) PresentConflict(ctx context.Context, req PresentRequest) ([]lines.Line, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in PresenterFunc.PresentConflict is misuse")
	}
	if f == nil {
		return nil, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Presenter",
			Reason: "nil PresenterFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

type gitPresenter struct{}

// DefaultPresenter returns Git's conflict-marker [Presenter] supporting
// [StyleMerge], [StyleDiff3], and [StyleZDiff3].
func DefaultPresenter() Presenter {
	return gitPresenter{}
}

func satAddInt64(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

func markerLineByteCount(markerSize int, label, eol string) int64 {
	n := satAddInt64(int64(markerSize), int64(len(eol)))
	if label != "" {
		n = satAddInt64(n, 1)
		n = satAddInt64(n, int64(len(label)))
	}
	return n
}

func portionWithTerminatorByteCount(part []lines.Line, eol string) int64 {
	if len(part) == 0 {
		return 0
	}
	var total int64
	for _, l := range part {
		total = satAddInt64(total, int64(len(l.Raw)))
	}
	if !part[len(part)-1].HasFinalLF() {
		total = satAddInt64(total, int64(len(eol)))
	}
	return total
}

func defaultPresentByteCount(req PresentRequest) int64 {
	eol := MarkerEOL(req.BaseLines, req.OursLines, req.TheirsLines, req.Region.Ours.Start, req.Region.Theirs.Start)
	oursPart := req.OursLines[req.Region.Ours.Start:req.Region.Ours.End()]
	theirsPart := req.TheirsLines[req.Region.Theirs.Start:req.Region.Theirs.End()]

	total := markerLineByteCount(req.MarkerSize, req.OursLabel, eol)
	total = satAddInt64(total, portionWithTerminatorByteCount(oursPart, eol))
	if req.Style == StyleDiff3 || req.Style == StyleZDiff3 {
		basePart := req.BaseLines[req.Region.Base.Start:req.Region.Base.End()]
		total = satAddInt64(total, markerLineByteCount(req.MarkerSize, req.BaseLabel, eol))
		total = satAddInt64(total, portionWithTerminatorByteCount(basePart, eol))
	}
	total = satAddInt64(total, markerLineByteCount(req.MarkerSize, "", eol))
	total = satAddInt64(total, portionWithTerminatorByteCount(theirsPart, eol))
	total = satAddInt64(total, markerLineByteCount(req.MarkerSize, req.TheirsLabel, eol))
	return total
}

func appendMarkerLines(dst []lines.Line, ch byte, markerSize int, label, eol string) []lines.Line {
	var b strings.Builder
	b.Grow(markerSize + 1 + len(label) + len(eol))
	b.WriteString(strings.Repeat(string(ch), markerSize))
	if label != "" {
		b.WriteByte(' ')
		b.WriteString(label)
	}
	b.WriteString(eol)
	raw := b.String()
	if strings.IndexByte(label, '\n') < 0 {
		return append(dst, lines.Line{Raw: raw})
	}
	return append(dst, lines.SplitLines([]byte(raw))...)
}

func appendPortionWithTerminator(dst []lines.Line, part []lines.Line, eol string) []lines.Line {
	if len(part) == 0 {
		return dst
	}
	dst = append(dst, part...)
	last := &dst[len(dst)-1]
	if !last.HasFinalLF() {
		last.Raw += eol
	}
	return dst
}

func (gitPresenter) PresentConflict(ctx context.Context, req PresentRequest) ([]lines.Line, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in DefaultPresenter.PresentConflict is misuse")
	}
	if !req.Style.Valid() {
		return nil, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Style",
			Value:  req.Style.String(),
			Reason: "conflict style must be merge, diff3, or zdiff3",
		}
	}
	if req.MarkerSize <= 0 || req.MarkerSize > math.MaxInt32 {
		return nil, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "MarkerSize",
			Value:  fmt.Sprintf("%d", req.MarkerSize),
			Reason: "marker size must be in [1, 2147483647]",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateSingleRegionBounds(SeamPresenter, "default", req.Path, req.RegionIndex, req.Region, len(req.BaseLines), len(req.OursLines), len(req.TheirsLines)); err != nil {
		return nil, err
	}

	eol := MarkerEOL(req.BaseLines, req.OursLines, req.TheirsLines, req.Region.Ours.Start, req.Region.Theirs.Start)
	oursPart := req.OursLines[req.Region.Ours.Start:req.Region.Ours.End()]
	theirsPart := req.TheirsLines[req.Region.Theirs.Start:req.Region.Theirs.End()]

	capHint := len(oursPart) + len(theirsPart) + 4
	if req.Style == StyleDiff3 || req.Style == StyleZDiff3 {
		capHint += req.Region.Base.Count + 1
	}
	out := make([]lines.Line, 0, capHint)

	out = appendMarkerLines(out, '<', req.MarkerSize, req.OursLabel, eol)
	out = appendPortionWithTerminator(out, oursPart, eol)

	if req.Style == StyleDiff3 || req.Style == StyleZDiff3 {
		basePart := req.BaseLines[req.Region.Base.Start:req.Region.Base.End()]
		out = appendMarkerLines(out, '|', req.MarkerSize, req.BaseLabel, eol)
		out = appendPortionWithTerminator(out, basePart, eol)
	}

	out = appendMarkerLines(out, '=', req.MarkerSize, "", eol)
	out = appendPortionWithTerminator(out, theirsPart, eol)
	out = appendMarkerLines(out, '>', req.MarkerSize, req.TheirsLabel, eol)

	return out, nil
}

// validateSeamLines validates a resolver or presenter line slice: no empty line
// values, no bytes after a line's first LF, and no incomplete line before the
// end of the slice.
func validateSeamLines(role SeamRole, seamName, path string, regionIdx int, ans []lines.Line) error {
	for i, l := range ans {
		if l.Raw == "" {
			return &InvalidSeamAnswerError{
				Role:         role,
				Seam:         seamName,
				Path:         path,
				RegionIndex:  regionIdx,
				HasRegion:    true,
				LineIndex:    i,
				HasLineIndex: true,
				Rule:         "empty_line",
				Detail:       "line value must not be empty",
			}
		}
		lf := strings.IndexByte(l.Raw, '\n')
		if lf >= 0 && lf != len(l.Raw)-1 {
			return &InvalidSeamAnswerError{
				Role:         role,
				Seam:         seamName,
				Path:         path,
				RegionIndex:  regionIdx,
				HasRegion:    true,
				LineIndex:    i,
				HasLineIndex: true,
				Answer:       l.Raw,
				Rule:         "bytes_after_lf",
				Detail:       "line contains bytes after its first LF",
			}
		}
		if lf < 0 && i < len(ans)-1 {
			return &InvalidSeamAnswerError{
				Role:         role,
				Seam:         seamName,
				Path:         path,
				RegionIndex:  regionIdx,
				HasRegion:    true,
				LineIndex:    i,
				HasLineIndex: true,
				Answer:       l.Raw,
				Rule:         "incomplete_interior_line",
				Detail:       "incomplete line lacking terminal LF precedes later lines in answer",
			}
		}
	}
	return nil
}
