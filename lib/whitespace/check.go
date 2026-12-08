package whitespace

import "bytes"

// ViolationSpan identifies a non-empty byte range [Start, End) in a checked
// line violating Flag (0 <= Start < End <= len(line)).
type ViolationSpan struct {
	Flag  Flag
	Start int
	End   int
}

func isASCIIWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

// CheckLine checks line against rule, returning the bitmask of violated flags
// and the ordered non-overlapping byte spans of in-line violations.
func CheckLine(line string, rule Rule) (Flag, []ViolationSpan) {
	var violated Flag
	var spans []ViolationSpan

	bodyEnd := len(line)
	hasLF := bodyEnd > 0 && line[bodyEnd-1] == '\n'
	if hasLF {
		bodyEnd--
		if rule.Flags&CRAtEOL != 0 && bodyEnd > 0 && line[bodyEnd-1] == '\r' {
			bodyEnd--
		}
	} else if rule.Flags&IncompleteLine != 0 {
		violated |= IncompleteLine
	}

	// Find trailing whitespace span at end of content if BlankAtEOL is active.
	contentEnd := bodyEnd
	if rule.Flags&BlankAtEOL != 0 {
		for contentEnd > 0 && isASCIIWhitespace(line[contentEnd-1]) {
			contentEnd--
		}
		if contentEnd < bodyEnd {
			violated |= BlankAtEOL
		}
	}

	// Scan leading indentation (spaces and tabs before the first non-indent byte).
	segStart := 0
	pos := 0
	for pos < contentEnd && (line[pos] == ' ' || line[pos] == '\t') {
		if line[pos] == '\t' {
			if rule.Flags&SpaceBeforeTab != 0 && segStart < pos {
				violated |= SpaceBeforeTab
				spans = append(spans, ViolationSpan{
					Flag:  SpaceBeforeTab,
					Start: segStart,
					End:   pos,
				})
			} else if rule.Flags&TabInIndent != 0 {
				violated |= TabInIndent
				spans = append(spans, ViolationSpan{
					Flag:  TabInIndent,
					Start: pos,
					End:   pos + 1,
				})
			}
			pos++
			segStart = pos
			continue
		}
		pos++
	}

	tabWidth := effectiveTabWidth(rule.TabWidth)
	if rule.Flags&IndentWithNonTab != 0 && pos-segStart >= tabWidth {
		violated |= IndentWithNonTab
		spans = append(spans, ViolationSpan{
			Flag:  IndentWithNonTab,
			Start: segStart,
			End:   pos,
		})
	}

	if contentEnd < bodyEnd {
		spans = append(spans, ViolationSpan{
			Flag:  BlankAtEOL,
			Start: contentEnd,
			End:   bodyEnd,
		})
	}

	return violated, spans
}

// IsBlankLine reports whether every byte in b is ASCII whitespace
// (' ', '\t', '\n', '\r', '\v', '\f').
func IsBlankLine(b []byte) bool {
	for _, c := range b {
		if !isASCIIWhitespace(c) {
			return false
		}
	}
	return true
}

// CountTrailingBlankLines counts trailing blank lines at the end of data.
func CountTrailingBlankLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	end := len(data)
	if data[end-1] == '\n' {
		end--
	}
	count := 0
	for {
		lineStart := bytes.LastIndexByte(data[:end], '\n') + 1
		if !IsBlankLine(data[lineStart:end]) {
			break
		}
		count++
		if lineStart == 0 {
			break
		}
		end = lineStart - 1
	}
	return count
}

// FirstAddedBlankAtEOF returns the 1-based line number in newData where newly
// added trailing blank lines at EOF start when newData has strictly more
// trailing blank lines than oldData, or 0 otherwise.
func FirstAddedBlankAtEOF(oldData, newData []byte) int {
	oldTrailing := CountTrailingBlankLines(oldData)
	newTrailing := CountTrailingBlankLines(newData)
	if newTrailing <= oldTrailing {
		return 0
	}
	return lineCount(newData) - newTrailing + 1
}

func lineCount(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}
